import { browser } from "$app/env";
import { tr } from "#lib/i18n.svelte.js";
import { sendToPortal, TOOL_ID, type PortalMessage } from "./transport";

const GATEWAY_AUDIENCE = "https://api.kombify.io";
const AUTH_REQUEST_TIMEOUT_MS = 30_000;
const GATEWAY_TOKEN_REQUEST_TIMEOUT_MS = 10_000;
const AUTH_TOKEN_CACHE_MS = 4 * 60_000;
const GATEWAY_TOKEN_CACHE_SKEW_MS = 30_000;
// Floor between parent SSO refreshes. The parent caps /api/tools/sso-refresh
// at 10/user/60s; staying above 6s/req keeps a persistent auth failure from
// bursting past that cap into a 429 loop.
const MIN_AUTH_REQUEST_INTERVAL_MS = 6_500;
// The first request can be lost while the parent shell is mounting. Re-send
// only once after the portal's documented rate-limit floor, while retaining a
// finite overall wait so an unavailable parent cannot create a retry loop.
const AUTH_REQUEST_RETRY_DELAY_MS = MIN_AUTH_REQUEST_INTERVAL_MS;

export class PortalAuthError extends Error {
  constructor(
    message: string,
    readonly code: string | number | undefined,
    readonly retryable: boolean | undefined,
  ) {
    super(message);
    this.name = "PortalAuthError";
  }
}

const pendingAuthWaiters: Array<{
  resolve: (token: string) => void;
  reject: (error: Error) => void;
}> = [];
const pendingGatewayTokenWaiters: Array<{
  resolve: (token: string) => void;
  reject: (error: Error) => void;
}> = [];
let pendingAuthError: PortalAuthError | null = null;
let authRequestTimeout: ReturnType<typeof setTimeout> | null = null;
let authRequestRetryTimeout: ReturnType<typeof setTimeout> | null = null;
let gatewayTokenRequestTimeout: ReturnType<typeof setTimeout> | null = null;
let lastAuthRequestSentAt = 0;
let cachedAuthToken: { token: string; receivedAt: number } | null = null;
let cachedGatewayToken: {
  token: string;
  audience: string;
  expiresAt?: number;
  receivedAt: number;
} | null = null;

/** A portal response from a previous page identity cannot serve this one. */
export function clearPortalTokens(): void {
  cachedAuthToken = null;
  cachedGatewayToken = null;
  pendingAuthError = null;
  const error = new Error("Portal account changed");
  rejectAuthWaiters(error);
  rejectGatewayTokenWaiters(error);
}

export interface AuthTokenRequestOptions {
  /**
   * Ask the portal to mint a new launch token instead of re-sending its
   * cached one. Launch tokens are single-use; portal-verify refuses a token
   * this browser can no longer prove it exchanged.
   */
  fresh?: boolean;
}

export function requestAuthToken(
  options: AuthTokenRequestOptions = {},
): Promise<string> {
  if (!browser || window.parent === window) {
    return Promise.reject(new Error("Embedded auth bridge unavailable"));
  }

  const fresh = options.fresh === true;
  if (fresh) {
    cachedAuthToken = null;
  } else if (
    cachedAuthToken &&
    Date.now() - cachedAuthToken.receivedAt < AUTH_TOKEN_CACHE_MS
  ) {
    return Promise.resolve(cachedAuthToken.token);
  }

  // Throttle sequential refreshes (concurrent callers are coalesced below)
  // so a stuck 401 cannot spam the parent into a 429 rate-limit loop.
  if (
    !fresh &&
    pendingAuthWaiters.length === 0 &&
    Date.now() - lastAuthRequestSentAt < MIN_AUTH_REQUEST_INTERVAL_MS
  ) {
    return Promise.reject(new Error("Auth token request throttled"));
  }

  return new Promise((resolve, reject) => {
    const isFirstWaiter = pendingAuthWaiters.length === 0;
    pendingAuthWaiters.push({ resolve, reject });

    if (!isFirstWaiter) {
      if (fresh) sendAuthRequestToPortal(true);
      return;
    }

    sendAuthRequestToPortal(fresh);
    authRequestRetryTimeout = setTimeout(() => {
      if (pendingAuthWaiters.length === 0) return;
      sendAuthRequestToPortal(fresh);
    }, AUTH_REQUEST_RETRY_DELAY_MS);
    authRequestTimeout = setTimeout(() => {
      rejectAuthWaiters(
        pendingAuthError ??
          new PortalAuthError(
            tr("ui.postMessageBridge.authTokenRequestTimedOut"),
            "auth_request_timeout",
            true,
          ),
      );
    }, AUTH_REQUEST_TIMEOUT_MS);
  });
}

export function requestGatewayToken(
  audience: string = GATEWAY_AUDIENCE,
  options: { fresh?: boolean } = {},
): Promise<string> {
  if (!browser || window.parent === window) {
    return Promise.reject(new Error("Embedded gateway bridge unavailable"));
  }

  // Session renewal: the cached token was just refused upstream, so ask the
  // host to mint a new one instead of re-sending it.
  if (options.fresh) cachedGatewayToken = null;

  const now = Date.now();
  if (
    cachedGatewayToken &&
    cachedGatewayToken.audience === audience &&
    (!cachedGatewayToken.expiresAt ||
      now < cachedGatewayToken.expiresAt - GATEWAY_TOKEN_CACHE_SKEW_MS)
  ) {
    return Promise.resolve(cachedGatewayToken.token);
  }

  return new Promise((resolve, reject) => {
    const isFirstWaiter = pendingGatewayTokenWaiters.length === 0;
    pendingGatewayTokenWaiters.push({ resolve, reject });

    if (!isFirstWaiter) return;

    sendToPortal({ type: "gateway-token-request", tool: TOOL_ID, audience });
    gatewayTokenRequestTimeout = setTimeout(() => {
      rejectGatewayTokenWaiters(
        new Error(tr("ui.postMessageBridge.gatewayTokenRequestTimedOut")),
      );
    }, GATEWAY_TOKEN_REQUEST_TIMEOUT_MS);
  });
}

export function handleAuthToken(data: PortalMessage): void {
  if (typeof data.token === "string") {
    cachedAuthToken = { token: data.token, receivedAt: Date.now() };
    resolveAuthWaiters(data.token);
  }
}

export function handleGatewayToken(data: PortalMessage): void {
  if (
    typeof data.token === "string" &&
    (typeof data.audience !== "string" || data.audience === GATEWAY_AUDIENCE)
  ) {
    cachedGatewayToken = {
      token: data.token,
      audience:
        typeof data.audience === "string" ? data.audience : GATEWAY_AUDIENCE,
      expiresAt:
        typeof data.expiresAt === "number" ? data.expiresAt : undefined,
      receivedAt: Date.now(),
    };
    resolveGatewayTokenWaiters(data.token);
  }
}

export function handleAuthError(data: PortalMessage): void {
  cachedAuthToken = null;
  const error = new PortalAuthError(
    typeof data.message === "string"
      ? data.message
      : typeof data.error === "string"
        ? data.error
        : tr("ui.postMessageBridge.authenticationFailed"),
    typeof data.code === "string" || typeof data.code === "number"
      ? data.code
      : undefined,
    typeof data.retryable === "boolean" ? data.retryable : undefined,
  );
  if (error.retryable === false) {
    rejectAuthWaiters(error);
  } else if (pendingAuthWaiters.length > 0) {
    // Cloud may still renew its session and send auth-token. Keep the
    // original deadline; repeated errors must not extend the wait forever.
    pendingAuthError = error;
  }
}

export function handleGatewayTokenError(data: PortalMessage): void {
  cachedGatewayToken = null;
  rejectGatewayTokenWaiters(
    new Error(
      typeof data.error === "string"
        ? data.error
        : tr("ui.postMessageBridge.gatewayAuthenticationFailed"),
    ),
  );
}

function resolveAuthWaiters(token: string): void {
  pendingAuthError = null;
  if (authRequestTimeout) {
    clearTimeout(authRequestTimeout);
    authRequestTimeout = null;
  }
  if (authRequestRetryTimeout) {
    clearTimeout(authRequestRetryTimeout);
    authRequestRetryTimeout = null;
  }

  const waiters = pendingAuthWaiters.splice(0);
  for (const waiter of waiters) {
    waiter.resolve(token);
  }
}

export function rejectAuthWaiters(error: Error): void {
  pendingAuthError = null;
  if (authRequestTimeout) {
    clearTimeout(authRequestTimeout);
    authRequestTimeout = null;
  }
  if (authRequestRetryTimeout) {
    clearTimeout(authRequestRetryTimeout);
    authRequestRetryTimeout = null;
  }

  const waiters = pendingAuthWaiters.splice(0);
  for (const waiter of waiters) {
    waiter.reject(error);
  }
}

function sendAuthRequestToPortal(fresh = false): void {
  lastAuthRequestSentAt = Date.now();
  sendToPortal({
    type: "auth-request",
    tool: TOOL_ID,
    ...(fresh ? { fresh: true } : {}),
  });
}

function resolveGatewayTokenWaiters(token: string): void {
  if (gatewayTokenRequestTimeout) {
    clearTimeout(gatewayTokenRequestTimeout);
    gatewayTokenRequestTimeout = null;
  }

  const waiters = pendingGatewayTokenWaiters.splice(0);
  for (const waiter of waiters) {
    waiter.resolve(token);
  }
}

export function rejectGatewayTokenWaiters(error: Error): void {
  if (gatewayTokenRequestTimeout) {
    clearTimeout(gatewayTokenRequestTimeout);
    gatewayTokenRequestTimeout = null;
  }

  const waiters = pendingGatewayTokenWaiters.splice(0);
  for (const waiter of waiters) {
    waiter.reject(error);
  }
}
