/**
 * postMessage Bridge for Embedded Mode
 *
 * Provides bidirectional communication between the embedded app (iframe)
 * and the parent kombify Cloud Portal.
 *
 * Inbound messages (portal → app):
 *   { type: 'navigate', path: '/stacks/abc' }
 *   { type: 'refresh' }            full reload of the frame
 *   { type: 'host-refresh' }       re-read the data on screen without a reload
 *                                  (the host started or changed something the
 *                                  frame would otherwise only see on its poll)
 *   { type: 'theme', value: 'dark' | 'light' }
 *     with optional systemCardShape: 'square' | 'app'
 *     with optional finish: 'kombify'|'liquid'|'frost'|'expressive'|'aurora'
 *     (since 2026-08-19 — the §4 host design context; unknown/absent values
 *     are ignored so older portals stay compatible)
 *   { type: 'identity', value: { name, characterId, animationStyle } }
 *   { type: 'auth-token', token: '<sso-jwt>' }
 *   { type: 'auth-error', error: '...' }
 *   { type: 'gateway-token', token: '<auth0-api-access-token>', audience: 'https://api.kombify.io', expiresAt?: number }
 *   { type: 'gateway-token-error', error: '...' }
 *   { type: 'ai-handover-ack', correlation_id: '...', status: 'accepted' | 'session-ready' | 'failed', ... }
 *   { type: 'view-context-request' }   the host asks for the current view
 *                                      context (after `ready`, after a frame load)
 *   { type: 'creation-command', schema: 'homelab.creation-event/v1', command, ... }
 *     the embedded creation module's commands (see `#lib/creation/core`)
 *
 * Outbound messages (app → portal):
 *   { type: 'ready', tool: 'kombifystack', chrome: { overlayControls, companion } }
 *   { type: 'navigate', path: '/some/portal/path' }
 *   { type: 'resize', height: number }
 *   { type: 'auth-request', tool: 'kombifystack' }
 *   { type: 'gateway-token-request', tool: 'kombifystack', audience: 'https://api.kombify.io' }
 *   { type: 'ai-handover', tool: 'kombifystack', ... }
 *   { type: 'view-context', tool: 'kombifystack', schema: 'kombify.view-context.v1', seq, route, title, ... }
 *     the page and object the user is looking at, ids and codes only
 *     (see `#lib/view-context.ts`)
 *   { type: 'creation-event', schema: 'homelab.creation-event/v1', event, ... }
 */

import { browser } from "$app/env";
import { goto } from "$app/navigation";
import { theme } from "./theme";
import { setStackIdentity, type StackIdentity } from "./stackIdentity";
import {
  hostNavigationRequested,
  isSafeInternalPath,
  withHostNavigation,
} from "#lib/embedded-navigation.js";
import {
  VIEW_CONTEXT_SCHEMA,
  sanitizeViewContext,
  type ViewContextInput,
} from "#lib/view-context.js";

import {
  CREATION_EMBED_PATH,
  parseCreationCommand,
  type CreationCommand,
} from "#lib/creation/core/embed-contract.js";

import { tr } from "#lib/i18n.svelte.js";
const TOOL_ID = "kombifystack";
/** Same payload as `@kombify/embed` `PORTAL_CHROME_HOST_SHELL`. */
const PORTAL_EMBED_CHROME = {
  overlayControls: "host",
  companion: "host",
} as const;
const GATEWAY_AUDIENCE = "https://api.kombify.io";
const AUTH_REQUEST_TIMEOUT_MS = 30_000;
const GATEWAY_TOKEN_REQUEST_TIMEOUT_MS = 10_000;
const AUTH_TOKEN_CACHE_MS = 4 * 60_000;
const GATEWAY_TOKEN_CACHE_SKEW_MS = 30_000;
const AI_HANDOVER_REQUEST_TIMEOUT_MS = 70_000;
const AI_HANDOVER_ACK_SCHEMA = "kombify.ai-handover-ack.v1";
// Floor between parent SSO refreshes. The parent caps /api/tools/sso-refresh
// at 10/user/60s; staying above 6s/req keeps a persistent auth failure from
// bursting past that cap into a 429 loop.
const MIN_AUTH_REQUEST_INTERVAL_MS = 6_500;
// The first request can be lost while the parent shell is mounting. Re-send
// only once after the portal's documented rate-limit floor, while retaining a
// finite overall wait so an unavailable parent cannot create a retry loop.
const AUTH_REQUEST_RETRY_DELAY_MS = MIN_AUTH_REQUEST_INTERVAL_MS;
const DEFAULT_PORTAL_ORIGINS = [
  "https://app.kombify.io",
  "https://dashboard.kombify.io",
  "https://kombify.io",
  "https://kombify.dev",
];

interface PortalMessage {
  type: string;
  [key: string]: unknown;
}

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

export type AiErrorHandoverRequest =
  | {
      schema: "kombify.ai-handover.v2";
      targetPanelMode: "server" | "ril" | "ai" | "assistant";
      harnessId: "ril-ops" | "kombify-ai";
      prompt: string;
      errorContext: Record<string, unknown>;
    }
  | {
      schema: "kombify.ai-handover.v1";
      targetPanelMode: "support" | "server" | "ril" | "ai" | "assistant";
      agentId?: "kombify-support";
      harnessId?: "ril-ops" | "kombify-ai" | "support";
      prompt: string;
      errorContext: Record<string, unknown>;
    };

export interface AiErrorHandoverFailure {
  code: string;
  message: string;
  retryable: boolean;
}

export type AiErrorHandoverUpdate =
  | { status: "accepted"; duplicate?: true }
  | { status: "session-ready"; sessionId: string; duplicate?: true }
  | {
      status: "failed";
      error: AiErrorHandoverFailure;
      duplicate?: true;
    };

let initialized = false;
const hostRefreshListeners = new Set<() => void>();
const viewContextRequestListeners = new Set<() => void>();
const creationCommandListeners = new Set<(command: CreationCommand) => void>();
// Monotone per document, so the host can order messages and drop a late one.
let viewContextSeq = 0;
let lastViewContextSignature = "";
let allowedOrigins = new Set<string>();
let targetOrigin: string | null = null;
let resizeObserver: ResizeObserver | null = null;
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
const pendingAiHandovers = new Map<
  string,
  {
    listeners: Set<(update: AiErrorHandoverUpdate) => void>;
    timeout: ReturnType<typeof setTimeout>;
  }
>();

function normalizeOrigin(raw: string | null | undefined): string | null {
  if (!raw) return null;

  try {
    const url = new URL(raw);
    if (url.protocol === "http:" || url.protocol === "https:") {
      return url.origin;
    }
  } catch {
    return null;
  }

  return null;
}

/**
 * Initialize the postMessage bridge. Only activates when running in an iframe.
 * @param portalOrigin — The exact expected origin of the parent portal.
 *                        If not provided, only known default origins or local dev origins are inferred.
 */
export function initBridge(portalOrigin?: string): void {
  if (!browser || initialized) return;
  if (window.parent === window) return; // Not in iframe

  initialized = true;
  const origins = resolvePortalOrigins(portalOrigin);
  allowedOrigins = new Set(origins);
  targetOrigin = origins[0] ?? null;

  window.addEventListener("message", handleMessage);

  // Notify parent that the app is ready
  sendToPortal({ type: "ready", tool: TOOL_ID, chrome: PORTAL_EMBED_CHROME });

  // Auto-resize: observe document height changes and notify parent
  startResizeObserver();
}

/** Tear down the bridge (for cleanup). */
export function destroyBridge(): void {
  if (!browser || !initialized) return;
  initialized = false;
  allowedOrigins = new Set();
  targetOrigin = null;
  window.removeEventListener("message", handleMessage);
  resizeObserver?.disconnect();
  resizeObserver = null;
  rejectAuthWaiters(new Error(tr("ui.postMessageBridge.bridgeDestroyed")));
  rejectGatewayTokenWaiters(
    new Error(tr("ui.postMessageBridge.bridgeDestroyed")),
  );
  clearPendingAiHandovers();
  lastViewContextSignature = "";
}

/**
 * Run `listener` whenever the host asks the frame to re-read its data. The
 * request arrives through the bridge's own origin-checked message handler, so
 * callers never listen to raw window messages. Returns the unsubscribe.
 */
export function onHostRefresh(listener: () => void): () => void {
  hostRefreshListeners.add(listener);
  return () => {
    hostRefreshListeners.delete(listener);
  };
}

/**
 * Run `listener` whenever the host asks for the current view context. Same
 * contract as `onHostRefresh`: the request is read by the bridge's own
 * origin-checked handler. Returns the unsubscribe.
 */
export function onViewContextRequest(listener: () => void): () => void {
  viewContextRequestListeners.add(listener);
  return () => {
    viewContextRequestListeners.delete(listener);
  };
}

/** Run `listener` for each creation command the host sends. Returns the unsubscribe. */
export function onCreationCommand(
  listener: (command: CreationCommand) => void,
): () => void {
  creationCommandListeners.add(listener);
  return () => {
    creationCommandListeners.delete(listener);
  };
}

/** True when this document runs inside a host page (the Cloud frame). */
export function isEmbeddedFrame(): boolean {
  return browser && window.parent !== window;
}

/**
 * Tell the host which page and object the user is looking at. The input is
 * reduced to ids and short codes first (`sanitizeViewContext`), so nothing a
 * page holds beyond that can reach the host. A message equal to the last one
 * is skipped unless `force` (the host asked, or refreshed); `cleared` tells
 * the host the app has nothing to describe. Returns whether a message was sent.
 */
export function publishViewContext(
  input: ViewContextInput,
  options: { force?: boolean; cleared?: boolean } = {},
): boolean {
  if (!isEmbeddedFrame()) return false;

  const body = sanitizeViewContext(
    options.cleared ? { route: input.route, title: input.title } : input,
  );
  const signature = `${options.cleared ? "cleared:" : ""}${JSON.stringify(body)}`;
  if (!options.force && signature === lastViewContextSignature) return false;

  lastViewContextSignature = signature;
  viewContextSeq += 1;
  sendToPortal({
    type: "view-context",
    tool: TOOL_ID,
    schema: VIEW_CONTEXT_SCHEMA,
    seq: viewContextSeq,
    ...(options.cleared ? { cleared: true } : {}),
    ...body,
  });
  return true;
}

/** Send a message to the parent portal. */
export function sendToPortal(msg: PortalMessage): void {
  if (!browser || window.parent === window) return;
  if (!targetOrigin) {
    const origins = resolvePortalOrigins();
    allowedOrigins = new Set(origins);
    targetOrigin = origins[0] ?? null;
  }
  if (!targetOrigin) return;
  window.parent.postMessage(msg, targetOrigin);
}

/** Request the portal to navigate to a path. */
export function requestPortalNavigation(path: string): void {
  sendToPortal({ type: "navigate", path });
}

/**
 * Resolve the parent portal origin so the embedded app can open a top-level
 * re-authentication window when an in-iframe SSO refresh fails.
 *
 * The tool iframe is sandboxed with `allow-popups-to-escape-sandbox` but
 * WITHOUT top-navigation, so a popup to this origin is the only way for the
 * user to revive a dead portal session from inside the frame. Returns the
 * pinned target when the bridge is initialised, otherwise falls back to the
 * inferred origin (ancestorOrigins -> referrer -> known defaults).
 */
export function getPortalOrigin(): string | null {
  if (!browser) return null;
  if (targetOrigin) return targetOrigin;
  const [origin] = resolvePortalOrigins();
  return origin ?? null;
}

/**
 * True when an AI handover can actually reach kombify Cloud. Standalone
 * sessions (homelab.kombify.io opened directly) have no parent shell and
 * nothing listens for the fallback event, so callers must not offer the
 * action there.
 */
export function aiErrorHandoverAvailable(): boolean {
  return browser && window.parent !== window;
}

/** Ask the parent kombify Cloud shell to open its AI panel with error context. */
export function requestAiErrorHandover(
  request: AiErrorHandoverRequest,
  onUpdate: (update: AiErrorHandoverUpdate) => void = () => undefined,
): boolean {
  if (!browser) return false;

  const message = buildAiErrorHandoverMessage(request);

  if (window.parent !== window) {
    const correlationId = createAiHandoverCorrelation(message);
    trackAiHandover(correlationId, onUpdate);
    sendToPortal(message);
    return true;
  }

  window.dispatchEvent(
    new CustomEvent("kombify:ai-handover", { detail: message }),
  );
  return false;
}

export function createAiErrorHandoverCorrelation(
  request: AiErrorHandoverRequest,
): string {
  return createAiHandoverCorrelation(buildAiErrorHandoverMessage(request));
}

export function cancelAiErrorHandoverUpdates(
  request: AiErrorHandoverRequest,
  listener: (update: AiErrorHandoverUpdate) => void,
): void {
  const correlationId = createAiErrorHandoverCorrelation(request);
  const pending = pendingAiHandovers.get(correlationId);
  if (!pending) return;
  pending.listeners.delete(listener);
  if (pending.listeners.size > 0) return;
  clearTimeout(pending.timeout);
  pendingAiHandovers.delete(correlationId);
}

function buildAiErrorHandoverMessage(
  request: AiErrorHandoverRequest,
): PortalMessage {
  return {
    type: "ai-handover",
    tool: TOOL_ID,
    schema: request.schema,
    target_panel: "floating",
    target_panel_mode: request.targetPanelMode,
    ...(request.harnessId ? { harness_id: request.harnessId } : {}),
    ...("agentId" in request && request.agentId
      ? { agent_id: request.agentId }
      : {}),
    prompt: request.prompt,
    error_context: stripUndefined(request.errorContext),
  };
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

// ── Internal ────────────────────────────────────────────────

function handleMessage(event: MessageEvent): void {
  if (event.source !== window.parent) return;

  // Validate origin against the inferred/configured parent portal allow-list.
  if (allowedOrigins.size > 0 && !allowedOrigins.has(event.origin)) return;

  const data = event.data as PortalMessage;
  if (!data || typeof data.type !== "string") return;

  switch (data.type) {
    case "navigate":
      if (typeof data.path === "string" && isSafeInternalPath(data.path)) {
        const path = hostNavigationRequested(new URL(window.location.href))
          ? withHostNavigation(data.path)
          : data.path;
        // The creation module sits in a host's dialog: moving it adds nothing
        // to the browser history the person shares with that page.
        goto(path, { replaceState: path.startsWith(CREATION_EMBED_PATH) });
      }
      break;

    case "refresh":
      window.location.reload();
      break;

    case "host-refresh":
      for (const listener of [...hostRefreshListeners]) {
        try {
          listener();
        } catch {
          // A page callback must not break the authenticated bridge.
        }
      }
      break;

    case "view-context-request":
      for (const listener of [...viewContextRequestListeners]) {
        try {
          listener();
        } catch {
          // A page callback must not break the authenticated bridge.
        }
      }
      break;

    case "creation-command": {
      const command = parseCreationCommand(data);
      if (!command) break;
      for (const listener of [...creationCommandListeners]) {
        try {
          listener(command);
        } catch {
          // A page callback must not break the authenticated bridge.
        }
      }
      break;
    }

    case "theme":
      if (data.value === "dark" || data.value === "light") {
        theme.setHostTheme(data.value);
      }
      if (data.systemCardShape === "square" || data.systemCardShape === "app") {
        theme.setSystemCardShape(data.systemCardShape);
      }
      // Optional since 2026-08-19: the portal may push the finish axis
      // (KOMBIFY-DESIGN-SYSTEM-STANDARD §4 host design context — the top
      // tier, this embedding only). Absent or unknown values are ignored,
      // so older portals keep working unchanged.
      theme.setHostFinish(data.finish);
      break;

    case "identity":
      setStackIdentity(isStackIdentity(data.value) ? data.value : null);
      break;

    case "auth-token":
      if (typeof data.token === "string") {
        cachedAuthToken = { token: data.token, receivedAt: Date.now() };
        resolveAuthWaiters(data.token);
      }
      break;

    case "gateway-token":
      if (
        typeof data.token === "string" &&
        (typeof data.audience !== "string" ||
          data.audience === GATEWAY_AUDIENCE)
      ) {
        cachedGatewayToken = {
          token: data.token,
          audience:
            typeof data.audience === "string"
              ? data.audience
              : GATEWAY_AUDIENCE,
          expiresAt:
            typeof data.expiresAt === "number" ? data.expiresAt : undefined,
          receivedAt: Date.now(),
        };
        resolveGatewayTokenWaiters(data.token);
      }
      break;

    case "auth-error": {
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
      break;
    }

    case "gateway-token-error":
      cachedGatewayToken = null;
      rejectGatewayTokenWaiters(
        new Error(
          typeof data.error === "string"
            ? data.error
            : tr("ui.postMessageBridge.gatewayAuthenticationFailed"),
        ),
      );
      break;

    case "ai-handover-ack":
      handleAiHandoverAcknowledgement(data);
      break;
  }
}

function handleAiHandoverAcknowledgement(data: PortalMessage): void {
  if (
    data.tool !== TOOL_ID ||
    data.schema !== AI_HANDOVER_ACK_SCHEMA ||
    (data.handover_schema !== "kombify.ai-handover.v2" &&
      data.handover_schema !== "kombify.ai-handover.v1") ||
    typeof data.correlation_id !== "string"
  ) {
    return;
  }

  const pending = pendingAiHandovers.get(data.correlation_id);
  if (!pending) return;

  const duplicate =
    data.duplicate === true ? ({ duplicate: true } as const) : {};

  if (data.status === "accepted") {
    notifyAiHandoverListeners(pending, { status: "accepted", ...duplicate });
    return;
  }

  if (
    data.status === "session-ready" &&
    typeof data.session_id === "string" &&
    data.session_id.trim().length > 0
  ) {
    completeAiHandover(data.correlation_id, {
      status: "session-ready",
      sessionId: data.session_id.trim(),
      ...duplicate,
    });
    return;
  }

  const failure = parseAiHandoverFailure(data.error);
  if (data.status === "failed" && failure) {
    completeAiHandover(data.correlation_id, {
      status: "failed",
      error: failure,
      ...duplicate,
    });
  }
}

function parseAiHandoverFailure(value: unknown): AiErrorHandoverFailure | null {
  if (!value || typeof value !== "object") return null;
  const candidate = value as Record<string, unknown>;
  if (
    typeof candidate.code !== "string" ||
    typeof candidate.message !== "string" ||
    typeof candidate.retryable !== "boolean"
  ) {
    return null;
  }

  return {
    code: candidate.code.slice(0, 160),
    message: candidate.message.slice(0, 400),
    retryable: candidate.retryable,
  };
}

function trackAiHandover(
  correlationId: string,
  listener: (update: AiErrorHandoverUpdate) => void,
): void {
  const existing = pendingAiHandovers.get(correlationId);
  if (existing) {
    existing.listeners.add(listener);
    return;
  }

  const timeout = setTimeout(() => {
    completeAiHandover(correlationId, {
      status: "failed",
      error: {
        code: "handover_timeout",
        message: tr("ui.postMessageBridge.kombifyAIDidNotConfirm"),
        retryable: true,
      },
    });
  }, AI_HANDOVER_REQUEST_TIMEOUT_MS);
  pendingAiHandovers.set(correlationId, {
    listeners: new Set([listener]),
    timeout,
  });
}

function completeAiHandover(
  correlationId: string,
  update: AiErrorHandoverUpdate,
): void {
  const pending = pendingAiHandovers.get(correlationId);
  if (!pending) return;
  clearTimeout(pending.timeout);
  pendingAiHandovers.delete(correlationId);
  notifyAiHandoverListeners(pending, update);
}

function notifyAiHandoverListeners(
  pending: { listeners: Set<(update: AiErrorHandoverUpdate) => void> },
  update: AiErrorHandoverUpdate,
): void {
  for (const listener of pending.listeners) {
    try {
      listener(update);
    } catch {
      // A rendering callback must not break the authenticated bridge.
    }
  }
}

function clearPendingAiHandovers(): void {
  for (const pending of pendingAiHandovers.values()) {
    clearTimeout(pending.timeout);
  }
  pendingAiHandovers.clear();
}

function stripUndefined(
  value: Record<string, unknown>,
): Record<string, unknown> {
  return Object.fromEntries(
    Object.entries(value).filter(([, entry]) => entry !== undefined),
  );
}

function createAiHandoverCorrelation(message: PortalMessage): string {
  const canonical = stableStringify(message);
  let first = 0x811c9dc5;
  let second = 0x9e3779b9;
  for (let index = 0; index < canonical.length; index += 1) {
    const char = canonical.charCodeAt(index);
    first = Math.imul(first ^ char, 0x01000193);
    second = Math.imul(second ^ char, 0x85ebca6b);
  }
  return `tsh_${(first >>> 0).toString(16).padStart(8, "0")}${(second >>> 0)
    .toString(16)
    .padStart(8, "0")}`;
}

function stableStringify(value: unknown): string {
  if (value === null || typeof value !== "object") {
    return JSON.stringify(value) ?? "undefined";
  }
  if (Array.isArray(value)) {
    return `[${value.map(stableStringify).join(",")}]`;
  }

  const object = value as Record<string, unknown>;
  return `{${Object.keys(object)
    .sort()
    .map((key) => `${JSON.stringify(key)}:${stableStringify(object[key])}`)
    .join(",")}}`;
}

function isStackIdentity(value: unknown): value is StackIdentity {
  if (!value || typeof value !== "object") return false;
  const candidate = value as Record<string, unknown>;

  return (
    typeof candidate.name === "string" &&
    typeof candidate.characterId === "string" &&
    typeof candidate.animationStyle === "string"
  );
}

function resolvePortalOrigins(portalOrigin?: string): string[] {
  const origins: string[] = [];
  const addConfigured = (origin: string | null) => {
    if (origin && !origins.includes(origin)) origins.push(origin);
  };

  const explicitOrigin = normalizeOrigin(portalOrigin);
  if (explicitOrigin) return [explicitOrigin];

  const ancestorOrigins = window.location.ancestorOrigins;
  if (ancestorOrigins && ancestorOrigins.length > 0) {
    const ancestorOrigin = normalizeOrigin(ancestorOrigins[0]);
    if (ancestorOrigin) return [ancestorOrigin];
  }

  const referrerOrigin = normalizeOrigin(document.referrer);
  if (referrerOrigin) return [referrerOrigin];

  for (const origin of DEFAULT_PORTAL_ORIGINS) {
    addConfigured(normalizeOrigin(origin));
  }

  return origins;
}

function startResizeObserver(): void {
  resizeObserver = new ResizeObserver(() => {
    const height = document.documentElement.scrollHeight;
    sendToPortal({ type: "resize", height });
  });
  resizeObserver.observe(document.documentElement);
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

function rejectAuthWaiters(error: Error): void {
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

function rejectGatewayTokenWaiters(error: Error): void {
  if (gatewayTokenRequestTimeout) {
    clearTimeout(gatewayTokenRequestTimeout);
    gatewayTokenRequestTimeout = null;
  }

  const waiters = pendingGatewayTokenWaiters.splice(0);
  for (const waiter of waiters) {
    waiter.reject(error);
  }
}
