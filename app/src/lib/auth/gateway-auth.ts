/**
 * Gateway token acquisition for the SaaS Homelab SPA.
 *
 * The Cloudflare edge at `api.kombify.io/v1/homelab/*` needs the user's
 * Auth0 access token (audience = the kombify API). Embedded Cloud frames get
 * that token from the parent portal. Standalone Universal Login users (including
 * the demo account) only mint a Homelab session cookie, so this module must
 * acquire the API token itself. Silent refresh first; auth init and the
 * recovery ladder start one SPA SSO round-trip so the operator is not stuck
 * on a dead error banner.
 *
 * Fail-closed: this never returns an empty/anonymous token.
 */
import type { Auth0Client } from "@auth0/auth0-spa-js";
import {
  currentAuthReturnTo,
  sanitizeAuthReturnTo,
} from "#lib/auth/login-experience.js";
import {
  isStepUpRequiredFailure,
  MFA_STEP_UP_ACR_VALUES,
  SHELL_TOKEN_UNAVAILABLE,
} from "#lib/auth/session-recovery.js";
import {
  hasShellBridge,
  readShellGatewayStatus,
  readShellGatewayToken,
} from "#lib/client/gateway-token-bridge.js";

const DOMAIN =
  (import.meta.env.VITE_AUTH0_DOMAIN as string | undefined)?.trim() ?? "";
const CLIENT_ID =
  (import.meta.env.VITE_AUTH0_SPA_CLIENT_ID as string | undefined)?.trim() ??
  "";
const AUDIENCE =
  (import.meta.env.VITE_AUTH0_AUDIENCE as string | undefined)?.trim() ?? "";

let client: Auth0Client | null = null;
let testClient: Auth0Client | null = null;
let loginRedirectStarted = false;
// A refused bearer invalidates only this tab's answers. A second tab may
// already hold a newer, valid session in the shared Auth0 cache.
let answerEpoch = 0;
let freshAnswerRequired = false;
// Concurrent callers share one silent acquisition and its outcome.
let tokenInFlight: Promise<string> | null = null;
// Set when Auth0 refused the refresh grant for a missing second factor
// (staff MFA). The same refresh token fails identically on every retry, so
// no silent call goes to Auth0 again until a step-up login completes.
let stepUpRefusal: unknown = null;
// The last renewal asked for a changed account, shared by checks close together.
const ACCOUNT_RENEWAL_PAUSE_MS = 10_000;
let accountRenewal: { at: number; done: Promise<boolean> } | null = null;

// Inside the Windows client the shell, not Auth0, supplies the token (platform-1fttu5): the client hands
// every Auth0 navigation to the system browser, where the SPA's login would complete outside this window,
// so on every start the window sat on "continue in your browser". "unknown" until the first ask in a
// WebView2 host; "shell" once this client's shell answered; "none" where no shell answered (another host,
// a browser).
let shellMode: "unknown" | "shell" | "none" = "unknown";
let shellToken: { accessToken: string; expiresAt: number } | null = null;
let shellModeInFlight: Promise<boolean> | null = null;
// A shell token is reused until a minute before it expires.
const SHELL_TOKEN_MARGIN_MS = 60_000;

/** Test seam: inject a fake Auth0Client. Pass null to reset. */
export function __setAuth0ClientForTest(c: Auth0Client | null): void {
  testClient = c;
  client = null;
  clientInFlight = null;
  clientEpoch++;
  forgetTokenAnswers();
  shellMode = "unknown";
  shellModeInFlight = null;
}

/** True when the SPA build carries the Auth0 + audience config for the gateway path. */
export function isGatewayAuthConfigured(): boolean {
  return Boolean(DOMAIN && CLIENT_ID && AUDIENCE);
}

// Concurrent first callers share one client construction. The epoch moves on
// every clear, so a construction that was already running when the session
// was cleared can tell that its client must never become the active one.
let clientInFlight: Promise<Auth0Client> | null = null;
let clientEpoch = 0;

async function createClient(epoch: number): Promise<Auth0Client> {
  // The Auth0 SDK is its own chunk, fetched on first use: a deployment
  // without gateway auth never loads it, and the app shell does not carry it.
  const { createAuth0Client } = await import("@auth0/auth0-spa-js");
  if (epoch !== clientEpoch) throw new Error("gateway_auth_cleared");
  const created = await createAuth0Client({
    domain: DOMAIN,
    clientId: CLIENT_ID,
    authorizationParams: {
      audience: AUDIENCE,
      scope: "openid profile email offline_access",
      redirect_uri:
        typeof window !== "undefined" ? window.location.origin : undefined,
    },
    useRefreshTokens: true,
    useRefreshTokensFallback: true,
    // Memory cache dropped the refresh token on every reload, so a later
    // silent renew had nothing to use once the Auth0 SSO cookie aged out.
    cacheLocation: "localstorage",
  });
  if (epoch !== clientEpoch) {
    // Signed out while this client was initializing: it may have rehydrated
    // tokens from storage, so it is logged out locally and never used.
    await created.logout({ openUrl: false }).catch(() => {});
    throw new Error("gateway_auth_cleared");
  }
  client = created;
  return created;
}

async function getClient(): Promise<Auth0Client> {
  if (testClient) return testClient;
  if (!isGatewayAuthConfigured()) {
    throw new Error("gateway_auth_not_configured");
  }
  if (client) return client;
  if (clientInFlight) return clientInFlight;
  const attempt: Promise<Auth0Client> = createClient(clientEpoch).finally(
    () => {
      // A rejected construction must not stay pinned for later callers.
      if (clientInFlight === attempt) clientInFlight = null;
    },
  );
  clientInFlight = attempt;
  return attempt;
}

/** Drop cached gateway tokens without navigating to Auth0 logout. */
export async function clearGatewayAuth(): Promise<void> {
  const active = testClient ?? client;
  client = null;
  clientInFlight = null;
  clientEpoch++;
  forgetTokenAnswers();
  if (!active) return;
  try {
    await active.logout({ openUrl: false });
  } catch {
    // Cache may already be empty or the SDK may not have a session.
  }
}

/** What this page remembers about the tokens of the account it belonged to. */
function forgetTokenAnswers(): void {
  discardGatewayAnswer();
  freshAnswerRequired = false;
  loginRedirectStarted = false;
  stepUpRefusal = null;
}

/** A scope conflict proves this answer unusable, even for the same subject.
 * Do not sign out another tab or clear a pending second-factor requirement. */
export function discardGatewayAnswer(): void {
  answerEpoch++;
  freshAnswerRequired = true;
  tokenInFlight = null;
  accountRenewal = null;
  shellToken = null;
}

function checkAnswerEpoch(epoch: number): void {
  if (epoch !== answerEpoch) throw new Error("gateway_account_changed");
}

/**
 * Drops the gateway tokens unless they are `account`'s. The Auth0 cache is
 * shared by all tabs: when another tab has signed in as `account`, it holds
 * that tab's new tokens, and clearing them would sign the other tab out.
 */
export async function keepGatewayAuthOnlyFor(account: {
  subject: string;
  orgId?: string | null;
}): Promise<void> {
  // The cache can hold the earlier account's tokens before anything here used
  // them, so it is looked at also when this page has no client yet.
  const holder = await getClient().catch(() => null);
  const held = await holder?.getUser().catch(() => undefined);
  if (
    held?.sub === account.subject &&
    (!held.org_id || !account.orgId || held.org_id === account.orgId)
  ) {
    forgetTokenAnswers();
    return;
  }
  await clearGatewayAuth();
}

/**
 * Consume an Auth0 SPA redirect on the app origin. Returns the post-login
 * path when this tab's SPA transaction claimed the query, otherwise null so
 * the v2 server callback can still run.
 */
export async function completeGatewayRedirectIfPresent(): Promise<
  string | null
> {
  if (typeof window === "undefined") return null;
  if (!isGatewayAuthConfigured() && !testClient) return null;
  const params = new URLSearchParams(window.location.search);
  if (!params.get("code") || !params.get("state")) return null;
  if (window.location.pathname.startsWith("/api/")) return null;

  try {
    const c = await getClient();
    const result = await c.handleRedirectCallback();
    const returnTo = sanitizeAuthReturnTo(
      (result?.appState as { returnTo?: string } | undefined)?.returnTo,
    );
    const url = new URL(window.location.href);
    url.searchParams.delete("code");
    url.searchParams.delete("state");
    window.history.replaceState(
      {},
      "",
      `${url.pathname}${url.search}${url.hash}`,
    );
    loginRedirectStarted = false;
    // The login completed (with the factor when it was a step-up); the new
    // token family in the cache refreshes normally again.
    stepUpRefusal = null;
    return returnTo;
  } catch {
    // Not this SPA client's transaction. Leave code+state for the v2
    // OIDC handler instead of destroying a cookie-session callback.
    return null;
  }
}

/**
 * Start the Auth0 SPA login that mints the API-audience token. Returns true
 * when navigation started. Standalone demo users land here after Universal
 * Login because the v2 cookie is not that token.
 *
 * It never forces a fresh credential login (no `prompt=login`/`max_age`):
 * a live Auth0 SSO session completes silently. After an MFA refusal it is a
 * step-up that asks only for the multi-factor acr, so the user confirms a
 * factor at most (LOGIN-STANDARD "One login per device").
 */
export async function startGatewayLogin(options?: {
  returnTo?: string | null;
}): Promise<boolean> {
  if (typeof window === "undefined") return false;
  if (!isGatewayAuthConfigured() && !testClient) return false;
  if (loginRedirectStarted) return true;
  // The Windows client's shell owns the token: an Auth0 navigation would only leave this window.
  if (await insideClientShell()) return false;

  const c = await getClient();
  if (typeof c.loginWithRedirect !== "function") return false;

  loginRedirectStarted = true;
  try {
    await c.loginWithRedirect({
      authorizationParams: {
        audience: AUDIENCE,
        scope: "openid profile email offline_access",
        redirect_uri: window.location.origin,
        ...(stepUpRefusal !== null
          ? { acr_values: MFA_STEP_UP_ACR_VALUES }
          : {}),
      },
      appState: {
        returnTo: sanitizeAuthReturnTo(
          options?.returnTo ?? currentAuthReturnTo(),
        ),
      },
    });
    return true;
  } catch (err) {
    loginRedirectStarted = false;
    throw err;
  }
}

/**
 * Wallet step-up: the Gateway refused a value release for a missing fresh
 * second factor (`wallet_step_up_required`). Starts the same Auth0 SPA login
 * that mints the API token, with the multi-factor acr, `max_age=0` and
 * `prompt=login`, so the new token's `auth_time` is this sign-in and its `amr`
 * carries the factor. The completed login replaces the cached token family, so
 * the next Gateway call sends the refreshed token. Returns false, without
 * navigating, where this build has no SPA client or the page is embedded
 * (Auth0 is not frameable; the parent portal owns the sign-in there).
 */
export async function startGatewayStepUp(options: {
  returnTo: string;
}): Promise<boolean> {
  if (typeof window === "undefined") return false;
  if (!isGatewayAuthConfigured() && !testClient) return false;
  if (window.parent !== window) return false;
  if (await insideClientShell()) return false;

  // Always navigate: an earlier login that never left the page must not
  // swallow the step-up.
  const c = await getClient();
  if (typeof c.loginWithRedirect !== "function") return false;

  loginRedirectStarted = true;
  try {
    await c.loginWithRedirect({
      authorizationParams: {
        audience: AUDIENCE,
        scope: "openid profile email offline_access",
        redirect_uri: window.location.origin,
        acr_values: MFA_STEP_UP_ACR_VALUES,
        max_age: 0,
        prompt: "login",
      },
      appState: { returnTo: sanitizeAuthReturnTo(options.returnTo) },
    });
    return true;
  } catch (err) {
    loginRedirectStarted = false;
    throw err;
  }
}

/** True while Auth0 refuses silent renewal until a second factor is confirmed. */
export function gatewayRenewalNeedsSecondFactor(): boolean {
  return stepUpRefusal !== null;
}

/**
 * Return the user's Auth0 access token for the kombify API audience.
 * Throws on failure (fail-closed) — callers must not treat a rejection as
 * "anonymous"; they should surface an error or use the parent-seed fallback.
 *
 * Silent-only: the SPA login round-trip lives in auth init / the recovery
 * ladder so a wizard holding unsaved state can refuse the navigation.
 */
export async function getGatewayToken(options?: {
  /**
   * Skip the cached token: the Gateway just refused it, so session renewal
   * asks Auth0 for a new one with the refresh token.
   */
  fresh?: boolean;
}): Promise<string> {
  if (stepUpRefusal !== null) throw stepUpRefusal;
  if (tokenInFlight) return tokenInFlight;
  const epoch = answerEpoch;
  const attempt = acquireGatewayToken(
    options?.fresh === true || freshAnswerRequired,
    epoch,
  ).finally(() => {
    if (tokenInFlight === attempt) tokenInFlight = null;
  });
  tokenInFlight = attempt;
  return attempt;
}

/**
 * Asks for a new token because the person's account may have changed since the
 * current one was issued: a token names the plan and the confirmed e-mail
 * address of its own moment, and the Gateway signs both from it. The current
 * token is still good, so a refusal changes nothing for the session and no
 * other caller waits on it.
 * True when a new token is in use.
 */
export function renewGatewayTokenForAccountChange(): Promise<boolean> {
  if (stepUpRefusal !== null) return Promise.resolve(false);
  if (
    !accountRenewal ||
    Date.now() - accountRenewal.at > ACCOUNT_RENEWAL_PAUSE_MS
  ) {
    accountRenewal = {
      at: Date.now(),
      done: requestGatewayAccessToken(true).then(
        () => true,
        () => false,
      ),
    };
  }
  return accountRenewal.done;
}

async function acquireGatewayToken(
  fresh: boolean,
  epoch: number,
): Promise<string> {
  try {
    const answer = await requestGatewayAccessToken(fresh);
    checkAnswerEpoch(epoch);
    freshAnswerRequired = false;
    return answer;
  } catch (err) {
    if (answerEpoch === epoch && isStepUpRequiredFailure(err))
      stepUpRefusal = err;
    throw err;
  }
}

async function requestGatewayAccessToken(fresh: boolean): Promise<string> {
  const epoch = answerEpoch;
  const fromShell = await shellGatewayToken(fresh, epoch);
  checkAnswerEpoch(epoch);
  if (fromShell !== null) return fromShell;
  const c = await getClient();
  checkAnswerEpoch(epoch);
  const token = await c.getTokenSilently({
    ...(fresh ? { cacheMode: "off" as const } : {}),
    authorizationParams: {
      audience: AUDIENCE,
      scope: "openid profile email offline_access",
    },
  });
  if (!token) {
    throw new Error("gateway_token_empty");
  }
  return token;
}

/**
 * True when this page runs in the Windows client and its shell supplies the token. The first call in a
 * WebView2 host asks the shell once; every browser answers false at once.
 */
async function insideClientShell(): Promise<boolean> {
  if (testClient || shellMode === "none" || !hasShellBridge()) return false;
  if (shellMode === "shell") return true;
  // A status read: it tells whether this client's shell answers, and mints nothing.
  shellModeInFlight ??= readShellGatewayStatus().then(
    (status) => {
      if (shellMode === "unknown")
        shellMode = status === null ? "none" : "shell";
      return shellMode === "shell";
    },
    () => shellMode === "shell",
  );
  return shellModeInFlight;
}

/** Resolves once the page is visible: a hidden page (a minimized window) asks for no new token. */
function whenVisible(): Promise<void> {
  if (
    typeof document === "undefined" ||
    document.visibilityState !== "hidden"
  ) {
    return Promise.resolve();
  }
  return new Promise((resolve) => {
    const shown = () => {
      if (document.visibilityState === "hidden") return;
      document.removeEventListener("visibilitychange", shown);
      resolve();
    };
    document.addEventListener("visibilitychange", shown);
  });
}

/**
 * The shell's token, or null where no shell of the Windows client answered (the SPA's Auth0 path then
 * runs as in a browser). Throws, fail-closed, when the shell answered but has no token to give (no
 * device sign-in of this account on this device, a refusal, a fault): the caller's renewal path takes
 * over, and no Auth0 navigation starts from inside the client.
 */
async function shellGatewayToken(
  fresh: boolean,
  epoch: number,
): Promise<string | null> {
  if (testClient || shellMode === "none" || !hasShellBridge()) return null;
  if (
    !fresh &&
    shellToken &&
    shellToken.expiresAt - SHELL_TOKEN_MARGIN_MS > Date.now()
  ) {
    return shellToken.accessToken;
  }
  // Every new token spends one exchange of the device's shared sign-in budget; a background call of a
  // hidden page waits until it is shown again instead (it continues with the token then).
  if (shellMode === "shell") await whenVisible();
  checkAnswerEpoch(epoch);
  const answer = await readShellGatewayToken(fresh);
  checkAnswerEpoch(epoch);
  if (answer === null) {
    if (shellMode === "unknown") {
      shellMode = "none";
      return null;
    }
    throw new Error("gateway_shell_token_unanswered");
  }
  shellMode = "shell";
  if (answer.status !== "ok") {
    shellToken = null;
    throw new Error(SHELL_TOKEN_UNAVAILABLE);
  }
  shellToken = { accessToken: answer.accessToken, expiresAt: answer.expiresAt };
  return answer.accessToken;
}
