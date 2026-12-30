/**
 * The one shared session renewal layer of the Homelab web client
 * (workspace platform/standards/AUTHENTICATION.md §6, "Session renewal, never
 * a sign-in error").
 *
 * A server answers a request whose session needs renewal with HTTP 401,
 * header `x-kombify-session-renewal: required` and JSON
 * `error_code: "session_renewal_required"` (with `reason` and a same-origin
 * `renew_url`) before any side effect. The kombify Gateway sends the same
 * header when it refuses the user's bearer. Every request of this app goes
 * through {@link fetchWithSessionRenewal}, which recognizes the signal, runs
 * ONE renewal for all waiting requests and replays each request once.
 *
 * Renewal stays in the page first. A standalone hosted session renews in place
 * with one exact-origin exchange against the kombify Cloud portal (no popup, no
 * window, no navigation); only a session that exchange cannot repair gets one
 * top-level Cloud launch, guarded against loops and unsaved input. Embedded
 * sessions ask their host. No renewal opens a popup.
 */
import { countedWrite } from "#lib/api/read-share.js";
import { withSentry } from "#lib/observability/sentry-lazy.js";

export const SESSION_RENEWAL_HEADER = "x-kombify-session-renewal";
export const SESSION_RENEWAL_ERROR_CODE = "session_renewal_required";
/** The request waits for session recovery. */
export const SESSION_RENEWAL_PENDING_CODE = "session_renewal_pending";
/** Same-origin renewal route (served by routes/auth/renew). */
export const SESSION_RENEWAL_ROUTE = "/auth/renew";

/**
 * The Cloud half of a quiet standalone renewal (Owner order platform-9w3x2x.6):
 * `POST /api/tools/sso-refresh` on the portal origin mints the identity-only
 * Homelab tool token, and the same-origin `POST /api/v1/auth/portal-verify`
 * right after it mints this app's own session cookie. Cloud admits the exact
 * origin and this exact intent header for that one path, because an application
 * CSRF token of another origin is unreadable.
 */
export const QUIET_RENEWAL_PATH = "/api/tools/sso-refresh";
export const QUIET_RENEWAL_HEADER = "x-homelab-renewal";
export const QUIET_RENEWAL_HEADER_VALUE = "1";
export const QUIET_RENEWAL_TOOL_ID = "kombifystack";
export const QUIET_RENEWAL_TIMEOUT_MS = 10_000;
/** The exact canonical portal origins Cloud admits a quiet renewal from. */
const QUIET_RENEWAL_PORTAL_ORIGINS: ReadonlySet<string> = new Set([
  "https://kombify.io",
  "https://app.kombify.io",
]);
const QUIET_RENEWAL_FRONT_DOOR_ORIGIN = "https://homelab.kombify.io";

/**
 * Renewal reasons that represent a definite session or device termination
 * rather than ordinary expiry: quiet Cloud renewal must never silently mint
 * a replacement browser session around them.
 */
const TERMINAL_QUIET_RENEWAL_REASONS: ReadonlySet<string> = new Set([
  "device_revoked",
  "session_revoked",
  "mfa_required",
]);

/**
 * 401 codes that name a fault of the edge↔origin trust material, not the
 * caller's session: the origin could not verify the gateway's signed decision
 * or identity/entitlement envelopes (a key rotation or a configuration
 * divergence between edge and origin). They arrive as 401 and no renewal
 * repairs them — a renewal loop that could not terminate went live 2026-09-12
 * to 2026-09-18. Every code stays excluded from session renewal.
 */
export const EDGE_TRUST_FAULT_CODES: ReadonlySet<string> = new Set([
  "edge_decision_unverifiable",
  "edge_flags_key_divergence",
  // pkg/middleware/edge_identity.go: the identity envelope or the entitlement
  // envelope did not verify.
  "edge_authentication_unverifiable",
  "edge_entitlements_unverifiable",
]);

/** True when a 401 is the origin refusing the edge's decision or envelope. */
export function isEdgeTrustFaultError(err: unknown): boolean {
  if (typeof err !== "object" || err === null) return false;
  const candidate = err as {
    status?: unknown;
    code?: unknown;
    details?: unknown;
  };
  if (candidate.status !== 401) return false;
  if (typeof candidate.code === "string") {
    if (EDGE_TRUST_FAULT_CODES.has(candidate.code)) return true;
  }
  const details = recordOf(candidate.details);
  return (
    (typeof details.reason_code === "string" &&
      EDGE_TRUST_FAULT_CODES.has(details.reason_code)) ||
    (typeof details.error_code === "string" &&
      EDGE_TRUST_FAULT_CODES.has(details.error_code))
  );
}

/** The client could not obtain the user's API token before sending. */
export const GATEWAY_TOKEN_UNAVAILABLE_CODE = "gateway_auth_unavailable";

export type SessionRenewalKind = "session" | "gateway";

export interface SessionRenewalSignal {
  kind: SessionRenewalKind;
  reason: string;
  /** Same-origin renewal route path. */
  renewUrl: string;
}

/** Thrown when session recovery is still pending. */
export class SessionRenewalPendingError extends Error {
  readonly status = 401;
  readonly code = SESSION_RENEWAL_PENDING_CODE;
  readonly retryable = true;
  constructor(
    message: string,
    readonly signal: SessionRenewalSignal,
    readonly url?: string,
    readonly method?: string,
  ) {
    super(message);
    this.name = "SessionRenewalPendingError";
  }
}

export function isSessionRenewalPending(err: unknown): boolean {
  if (typeof err !== "object" || err === null) return false;
  const { code, reason } = err as { code?: unknown; reason?: unknown };
  // API errors carry it as code, Wallet refusals as reason.
  return (
    code === SESSION_RENEWAL_PENDING_CODE ||
    reason === SESSION_RENEWAL_PENDING_CODE
  );
}

function recordOf(value: unknown): Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value)
    ? (value as Record<string, unknown>)
    : {};
}

function stringOf(value: unknown): string {
  return typeof value === "string" ? value.trim() : "";
}

function sameOriginPath(raw: string): string | null {
  if (!raw || typeof window === "undefined") return null;
  try {
    const url = new URL(raw, window.location.origin);
    if (url.origin !== window.location.origin) return null;
    return `${url.pathname}${url.search}`;
  } catch {
    return null;
  }
}

/** Reasons a Homelab session cookie renewal (not an API token) repairs. */
const SESSION_REASONS = new Set(["session_expired", "session_reprojection"]);

function kindFor(reason: string, viaGateway: boolean): SessionRenewalKind {
  if (!viaGateway) return "session";
  return SESSION_REASONS.has(reason) ? "session" : "gateway";
}

/**
 * Read the renewal signal off a response without consuming its body. Only a
 * 401 that carries the header or the error code is the signal; an
 * entitlement, role or ownership denial never is.
 */
export async function sessionRenewalSignalOf(
  response: Response,
  options: { viaGateway: boolean },
): Promise<SessionRenewalSignal | null> {
  if (response.status !== 401) return null;
  const flagged =
    response.headers.get(SESSION_RENEWAL_HEADER)?.trim().toLowerCase() ===
    "required";
  let body: Record<string, unknown> = {};
  try {
    body = recordOf(await response.clone().json());
  } catch {
    body = {};
  }
  const nested = recordOf(body.error);
  const details = recordOf(nested.details);
  const coded =
    body.error_code === SESSION_RENEWAL_ERROR_CODE ||
    nested.code === SESSION_RENEWAL_ERROR_CODE ||
    details.error_code === SESSION_RENEWAL_ERROR_CODE;
  if (!flagged && !coded) return null;
  const reason =
    stringOf(body.reason) ||
    stringOf(details.reason) ||
    stringOf(body.reason_code) ||
    "unspecified";
  return {
    kind: kindFor(reason, options.viaGateway),
    reason,
    renewUrl:
      sameOriginPath(stringOf(body.renew_url) || stringOf(details.renew_url)) ??
      SESSION_RENEWAL_ROUTE,
  };
}

/** The signal for a request that could not get its API token before sending. */
export function sessionRenewalSignalOfSendError(
  err: unknown,
): SessionRenewalSignal | null {
  if (recordOf(err).code !== GATEWAY_TOKEN_UNAVAILABLE_CODE) return null;
  return {
    kind: "gateway",
    reason: "gateway_token_unavailable",
    renewUrl: SESSION_RENEWAL_ROUTE,
  };
}

function isEmbedded(): boolean {
  return typeof window !== "undefined" && window.parent !== window;
}

function capture(
  signal: SessionRenewalSignal,
  outcome: string,
  rung: string,
): void {
  // Read now: the call may run after the SDK has loaded, on another page.
  const embedded = String(isEmbedded());
  const route =
    typeof window !== "undefined" ? window.location.pathname : undefined;
  withSentry((Sentry) => {
    Sentry.withScope((scope) => {
      scope.setTag("component", "session_renewal");
      scope.setTag("renewal_kind", signal.kind);
      scope.setTag("renewal_reason", signal.reason);
      scope.setTag("renewal_rung", rung);
      scope.setTag("outcome", outcome);
      scope.setTag("embedded", embedded);
      if (route !== undefined) {
        scope.setTag("route", route);
      }
      scope.setLevel(outcome === "renewed" ? "info" : "warning");
      Sentry.captureMessage("homelab_session_renewal");
    });
  });
}

export interface QuietRenewalDeployment {
  /** Hosted (Cloud) deployment; a self-hosted one has no portal to renew with. */
  hosted: boolean;
  authModeConfirmed: boolean;
  portalUrl: string | null;
}

/**
 * The Cloud origin a standalone quiet renewal may talk to, or null. Only a
 * hosted, confirmed deployment whose `portal_url` names an exact canonical
 * portal origin qualifies: the exchange sends the person's Cloud session
 * cookie, so an unvetted origin (including alternate ports or userinfo) is
 * never asked for anything. The explicit local development pair (`http:` or
 * `https:` on `localhost` / `127.0.0.1`) is the only non-production allowance.
 */
export function quietRenewalPortalOrigin(
  deployment: QuietRenewalDeployment,
  location: {
    origin?: string;
    protocol?: string;
    hostname: string;
  } | null = typeof window === "undefined" ? null : window.location,
): string | null {
  if (!location || !deployment.hosted || !deployment.authModeConfirmed)
    return null;
  let portal: URL;
  try {
    portal = new URL(deployment.portalUrl ?? "");
  } catch {
    return null;
  }
  if (portal.username || portal.password) return null;
  const locationOrigin =
    typeof location.origin === "string" && location.origin
      ? location.origin
      : "";
  let locationProtocol =
    typeof location.protocol === "string" && location.protocol
      ? location.protocol
      : "";
  if (!locationProtocol && locationOrigin) {
    try {
      locationProtocol = new URL(locationOrigin).protocol;
    } catch {
      locationProtocol = "";
    }
  }
  if (
    QUIET_RENEWAL_PORTAL_ORIGINS.has(portal.origin) &&
    locationOrigin === QUIET_RENEWAL_FRONT_DOOR_ORIGIN
  ) {
    return portal.origin;
  }
  const isHttpProtocol = (protocol: string) =>
    protocol === "http:" || protocol === "https:";
  const loopback = (host: string) =>
    host === "localhost" || host === "127.0.0.1";
  if (
    isHttpProtocol(portal.protocol) &&
    isHttpProtocol(locationProtocol) &&
    loopback(portal.hostname) &&
    loopback(location.hostname)
  ) {
    return portal.origin;
  }
  return null;
}

function renewalReasonOfError(err: unknown): string {
  const candidate = recordOf(err);
  const details = recordOf(candidate.details);
  return (
    stringOf(details.reason) ||
    stringOf(details.reason_code) ||
    stringOf(candidate.reason)
  );
}

function isTransientRenewalStatus(status: number): boolean {
  return status === 429 || status >= 500;
}

/** The double-submit token this page already holds; never another origin's. */
function csrfTokenFromCookie(): string {
  if (typeof document === "undefined") return "";
  for (const part of document.cookie.split(";")) {
    const separator = part.indexOf("=");
    if (separator < 0) continue;
    if (part.slice(0, separator).trim() !== "csrf_token") continue;
    return decodeURIComponent(part.slice(separator + 1).trim());
  }
  return "";
}

/**
 * The identity-only Homelab tool token, or null on a definite Cloud refusal
 * (401/403/400/404). Transient transport faults, timeouts, 429s and 5xx
 * answers throw so the caller preserves the unknown outcome without
 * navigating or consuming the loop-guard attempt marker.
 */
async function requestQuietToolToken(portal: string): Promise<string | null> {
  const response = await fetch(new URL(QUIET_RENEWAL_PATH, portal).toString(), {
    method: "POST",
    credentials: "include",
    headers: {
      "content-type": "application/json",
      [QUIET_RENEWAL_HEADER]: QUIET_RENEWAL_HEADER_VALUE,
    },
    body: JSON.stringify({ toolId: QUIET_RENEWAL_TOOL_ID }),
    signal: AbortSignal.timeout(QUIET_RENEWAL_TIMEOUT_MS),
  });
  if (isTransientRenewalStatus(response.status)) {
    throw Object.assign(
      new Error(`Quiet renewal portal unavailable: ${response.status}`),
      { status: response.status, retryable: true },
    );
  }
  if (response.status !== 200) return null;
  const body = await response.json().catch(() => null);
  const token = typeof body?.token === "string" ? body.token.trim() : "";
  if (!token) {
    throw Object.assign(new Error("Quiet renewal portal returned no token"), {
      status: 502,
      retryable: true,
    });
  }
  return token;
}

/**
 * Exchange the Cloud tool token for this app's own browser session. The body
 * carries no `portal_origin`: that field exists for a portal *embed* and is what
 * downgrades `homelab_session` to `SameSite=None; Partitioned`. A standalone page
 * keeps the ordinary `SameSite=Lax` session cookie. Transient transport faults,
 * 429s and 5xx answers throw instead of falling through to navigation.
 */
async function exchangeQuietToolToken(token: string): Promise<boolean> {
  // The session changes: no read from before it answers one after it.
  return countedWrite(() => sendQuietToolToken(token));
}

async function sendQuietToolToken(token: string): Promise<boolean> {
  const response = await fetch("/api/v1/auth/portal-verify", {
    method: "POST",
    credentials: "include",
    headers: {
      "content-type": "application/json",
      "x-csrf-token": csrfTokenFromCookie(),
    },
    body: JSON.stringify({ token }),
    signal: AbortSignal.timeout(QUIET_RENEWAL_TIMEOUT_MS),
  });
  if (isTransientRenewalStatus(response.status)) {
    throw Object.assign(
      new Error(`Quiet renewal exchange unavailable: ${response.status}`),
      { status: response.status, retryable: true },
    );
  }
  return response.ok;
}

class SessionRenewalStore {
  /** `clientSignIn`: only a new sign-in of the person in the Windows client renews. */
  confirmation = $state<{
    kind: SessionRenewalKind;
    clientSignIn?: boolean;
  } | null>(null);

  private inFlight = new Map<SessionRenewalKind, Promise<boolean>>();
  private signals = new Map<SessionRenewalKind, SessionRenewalSignal>();

  renew(signal: SessionRenewalSignal): Promise<boolean> {
    const running = this.inFlight.get(signal.kind);
    if (running) return running;
    this.signals.set(signal.kind, signal);
    const attempt = this.run(signal).finally(() => {
      this.inFlight.delete(signal.kind);
    });
    this.inFlight.set(signal.kind, attempt);
    return attempt;
  }

  private async run(signal: SessionRenewalSignal): Promise<boolean> {
    try {
      if (await this.renewQuietly(signal)) {
        this.confirmation = null;
        capture(signal, "renewed", "quiet");
        return true;
      }
    } catch (error) {
      const { isShellTokenUnavailable } =
        await import("#lib/auth/session-recovery.js");
      if (!isShellTokenUnavailable(error)) throw error;
      // The Windows client has no device sign-in for this account. Nothing in the
      // page repairs that and no browser opens by itself: the notice offers the
      // sign-in to the person.
      this.confirmation = { kind: signal.kind, clientSignIn: true };
      capture(signal, "pending", "client_sign_in");
      return false;
    }
    this.confirmation = { kind: signal.kind };
    if (!isEmbedded()) {
      const { authStore } = await import("#lib/stores/auth.svelte.js");
      const { navigateForSessionRenewal } =
        await import("#lib/auth/session-navigation.js");
      await navigateForSessionRenewal({
        kind: signal.kind,
        portalUrl: authStore.portalUrl,
        hosted: authStore.deploymentMode === "saas",
        authModeConfirmed: authStore.authModeConfirmed,
        renewUrl: signal.renewUrl,
      });
    }
    capture(signal, "pending", "reconnecting");
    return false;
  }

  private async renewQuietly(signal: SessionRenewalSignal): Promise<boolean> {
    if (signal.kind === "gateway") {
      const { getGatewayToken, gatewayRenewalNeedsSecondFactor } =
        await import("#lib/auth/gateway-auth.js");
      if (!gatewayRenewalNeedsSecondFactor()) {
        try {
          await getGatewayToken({ fresh: true });
          return true;
        } catch (error) {
          // Only a definite refusal permits an authorization navigation.
          const { isSilentAuthFailure } =
            await import("#lib/auth/session-recovery.js");
          if (!isSilentAuthFailure(error)) throw error;
        }
      }
      if (isEmbedded()) {
        const { initBridge, requestGatewayToken } =
          await import("#lib/stores/postMessageBridge.js");
        initBridge();
        await requestGatewayToken(undefined, { fresh: true });
        return true;
      }
      return false;
    }
    if (isEmbedded()) {
      const { refreshEmbeddedCloudSession } =
        await import("#lib/auth/embedded-session.js");
      return refreshEmbeddedCloudSession({ forcePortalVerify: true });
    }
    if (TERMINAL_QUIET_RENEWAL_REASONS.has(signal.reason)) {
      return false;
    }
    // whoami is the authoritative renewal signal. /auth/renew is an SPA
    // document, so fetching it cannot repair the cookie. This probe can adopt
    // server-side recovery or another tab's cookie; faults never navigate.
    const { probeV2WhoAmI, isV2WhoAmINoSession, isV2WhoAmIRenewal } =
      await import("#lib/api/auth.js");
    const { authStore } = await import("#lib/stores/auth.svelte.js");
    try {
      return await authStore.adoptV2Session(await probeV2WhoAmI());
    } catch (error) {
      if (!isV2WhoAmINoSession(error) && !isV2WhoAmIRenewal(error)) throw error;
      if (TERMINAL_QUIET_RENEWAL_REASONS.has(renewalReasonOfError(error))) {
        return false;
      }
    }
    // The cookie is gone or unusable and no server-side recovery adopted it.
    // A standalone hosted page renews in place before the caller may navigate:
    // one exact-origin Cloud exchange mints a fresh tool token, the same-origin
    // portal-verify mints this app's session, and the probe confirms it.
    return this.renewFromPortal();
  }

  /**
   * The quiet standalone exchange. It answers true only when this browser holds
   * a session the server has just accepted. A definite Cloud or exchange
   * refusal answers false, so the existing loop-guarded navigation contract is
   * preserved; transient network, timeout, 429 or 5xx faults throw so the
   * caller never navigates or consumes the attempt marker on an unknown outcome.
   */
  private async renewFromPortal(): Promise<boolean> {
    const { authStore } = await import("#lib/stores/auth.svelte.js");
    const portal = quietRenewalPortalOrigin({
      hosted: authStore.deploymentMode === "saas",
      authModeConfirmed: authStore.authModeConfirmed,
      portalUrl: authStore.portalUrl,
    });
    if (!portal) return false;
    const token = await requestQuietToolToken(portal);
    if (!token) return false;
    if (!(await exchangeQuietToolToken(token))) return false;
    const { probeV2WhoAmI, isV2WhoAmINoSession, isV2WhoAmIRenewal } =
      await import("#lib/api/auth.js");
    try {
      // The renewed session may be somebody else's: Cloud answers for whoever
      // is signed in there now.
      return await authStore.adoptV2Session(await probeV2WhoAmI());
    } catch (error) {
      if (!isV2WhoAmINoSession(error) && !isV2WhoAmIRenewal(error)) throw error;
      return false;
    }
  }

  async confirm(): Promise<void> {
    const request = this.confirmation;
    if (request) await this.renewFromControl(request.kind);
  }

  async onNavigation(): Promise<void> {
    const request = this.confirmation;
    if (request) await this.renewFromControl(request.kind).catch(() => false);
  }

  renewWithGesture(kind: SessionRenewalKind = "session"): Promise<boolean> {
    return this.renewFromControl(kind);
  }

  renewFromControl(kind: SessionRenewalKind = "session"): Promise<boolean> {
    return this.renew(
      this.signals.get(kind) ?? {
        kind,
        reason: "renewal_requested",
        renewUrl: SESSION_RENEWAL_ROUTE,
      },
    );
  }
}

export const sessionRenewal = new SessionRenewalStore();

export interface SessionRenewalFetchOptions {
  /** The request goes to the kombify Gateway with the user's API token. */
  viaGateway: boolean;
  url?: string;
  method?: string;
  /** Neutral wording for a request that waits for recovery. */
  pendingMessage: string;
  /** Renew, but reject instead of sending the request again. */
  once?: boolean;
}

/**
 * Send a request through the shared renewal layer. `send` builds and sends
 * the request; it runs again for the single replay, so it must rebuild
 * everything it needs (the bearer, a re-readable body). Resolves with the
 * response (the replay's, after a renewal). Rejects with
 * {@link SessionRenewalPendingError} while recovery remains pending, and with
 * `once` also after a renewal, because the request was not carried out.
 */
export async function fetchWithSessionRenewal(
  send: () => Promise<Response>,
  options: SessionRenewalFetchOptions,
): Promise<Response> {
  let signal: SessionRenewalSignal | null = null;
  try {
    const response = await send();
    signal = await sessionRenewalSignalOf(response, options);
    if (!signal) return response;
  } catch (err) {
    signal = sessionRenewalSignalOfSendError(err);
    if (!signal) throw err;
  }
  const pending = (current: SessionRenewalSignal) =>
    new SessionRenewalPendingError(
      options.pendingMessage,
      current,
      options.url,
      options.method,
    );
  if (typeof window === "undefined" || !(await sessionRenewal.renew(signal))) {
    throw pending(signal);
  }
  if (options.once) throw pending(signal);
  // The single replay. A replay that still needs renewal is not replayed
  // again: it stays pending, worded neutrally.
  let replay: Response;
  try {
    replay = await send();
  } catch (err) {
    const again = sessionRenewalSignalOfSendError(err);
    if (again) throw pending(again);
    throw err;
  }
  const again = await sessionRenewalSignalOf(replay, options);
  if (again) throw pending(again);
  return replay;
}
