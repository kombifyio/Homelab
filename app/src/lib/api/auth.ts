import { companion, companionRequest } from "#lib/creation/companion.js";
/**
 * kombify-Homelab API - Auth Module
 *
 * Authentication mode detection and configuration endpoints.
 */

import { ApiRequestError, fetchApi, post } from "./client";
import { earlyReadOr } from "./read-share";
import {
  SESSION_RENEWAL_ERROR_CODE,
  fetchWithSessionRenewal,
  isSessionRenewalPending,
  sessionRenewalSignalOf,
} from "#lib/auth/session-renewal.svelte.js";
import { tr } from "#lib/i18n.svelte.js";
import type {
  CloudStackIdentityPatch,
  CloudStackIdentityV1,
} from "./cloudStackIdentity";

// ============================================================================
// Types
// ============================================================================

export type AuthMode = "local" | "cloud";

export type DeploymentMode = "self-hosted" | "saas";

export type DeploymentEdition =
  "selfhost-oss" | "preview" | "saas-standalone" | "saas-embedded";

/**
 * Which Wallet backs the app: the built-in one of a self-hosted install
 * (`legacy`) or the person's central kombify Wallet (`kombify`, hosted).
 */
export type WalletSource = "legacy" | "kombify";

export interface AuthModeResponse {
  mode: AuthMode;
  edition?: DeploymentEdition;
  deployment_mode: DeploymentMode;
  is_first_run: boolean;
  cloud_auth_url: string | null;
  portal_url: string | null;
  allow_local_login: boolean;
  /** Absent on a backend that predates the central Wallet: `legacy`. */
  wallet_source?: WalletSource;
}

export interface CloudUser {
  sub: string;
  orgId?: string;
  tenantId?: string;
  email: string;
  email_verified: boolean;
  name: string;
  provider?: string;
  role?: string;
  given_name?: string;
  family_name?: string;
  roles: string[];
}

export interface V2WhoAmIResponse {
  subject: string;
  creationScope?: string;
  tenantId: string;
  orgId?: string;
  email?: string;
  provider?: string;
  role?: string;
}

export interface V2AuthProviderInfo {
  id: string;
  kind: string;
  issuer: string;
}

export interface LocalSessionLoginResponse {
  ok: boolean;
  email: string;
  provider: string;
}

import type { StackIdentity as OpenCoreStackIdentity } from "#lib/components/open-core/index.js";
import type { StackIdentityV2 } from "./cloudStackIdentity";

/**
 * The local Stack Identity: the open-core v1 fields plus the optional
 * stack_identity.v2 record (absent or null keeps the v1 fallback).
 */
export type StackIdentity = OpenCoreStackIdentity & {
  v2?: StackIdentityV2 | null;
};

export interface PortalVerifyResponse {
  cloud_user: {
    sub: string;
    email: string;
    name: string;
  };
  stack_identity?: StackIdentity;
}

export interface StackIdentitySettingsResponse {
  stack_identity?: StackIdentity;
  editable: boolean;
  /** Local copy sync state; absent before the homelab exists. */
  sync?: { cloud_revision: number; pending: boolean };
}

/** One kombify Cloud sync step (POST /api/v1/auth/stack-identity/sync). */
export interface StackIdentitySyncResponse extends StackIdentitySettingsResponse {
  action: "none" | "in_sync" | "adopt_cloud" | "push_local";
  reason: string;
  push?: { if_match: number; body: CloudStackIdentityPatch };
}

// ============================================================================
// API Functions
// ============================================================================

/**
 * Get current authentication mode and configuration
 * This endpoint does not require authentication
 */
export async function getAuthMode(): Promise<AuthModeResponse> {
  const res = await fetchApi<AuthModeResponse>("/api/v1/auth/mode", {
    credentials: "include",
  });
  return res.data;
}

/**
 * Complete OIDC callback flow
 * Called after redirect from the hosted cloud identity provider
 */
export async function completeOIDCCallback(
  code: string,
  state: string,
): Promise<{ token: string; user: CloudUser }> {
  const res = await fetchApi<{ token: string; user: CloudUser }>(
    "/api/v2/auth/callback",
    {
      method: "POST",
      body: JSON.stringify({ code, state }),
    },
  );
  return res.data;
}

/**
 * The origin of the page embedding this app, or undefined when it runs
 * top-level. The portal exchange sends it: the production portal is same-site
 * with this app, but a kombify Cloud Render PR preview frames it cross-site,
 * and the server issues cross-site browser cookies for that sanctioned origin
 * only when it knows the embedding origin.
 */
export function embeddingPortalOrigin(): string | undefined {
  if (typeof window === "undefined") return undefined;
  const ancestors = window.location?.ancestorOrigins;
  const ancestor = ancestors && ancestors.length > 0 ? ancestors[0] : "";
  if (ancestor && ancestor !== "null") return ancestor;
  if (typeof document === "undefined" || !document.referrer) return undefined;
  try {
    const origin = new URL(document.referrer).origin;
    return origin === window.location.origin ? undefined : origin;
  } catch {
    return undefined;
  }
}

/** portal-verify refused a launch token that was already exchanged. */
export const PORTAL_TOKEN_REPLAYED_REASON = "sso_token_replayed";

export function isReplayedPortalToken(err: unknown): boolean {
  if (typeof err !== "object" || err === null) return false;
  const candidate = err as { status?: unknown; details?: unknown };
  if (candidate.status !== 401) return false;
  const details = candidate.details;
  return (
    typeof details === "object" &&
    details !== null &&
    (details as { reason_code?: unknown }).reason_code ===
      PORTAL_TOKEN_REPLAYED_REASON
  );
}

/**
 * Verify a portal session token for SSO
 */
export async function verifyPortalToken(
  portalToken: string,
): Promise<PortalVerifyResponse> {
  const portalOrigin = embeddingPortalOrigin();
  const res = await fetchApi<PortalVerifyResponse>(
    "/api/v1/auth/portal-verify",
    {
      method: "POST",
      body: JSON.stringify({
        token: portalToken,
        ...(portalOrigin ? { portal_origin: portalOrigin } : {}),
      }),
    },
  );
  return res.data;
}

/** The session reads must answer inside the guard's patience. */
const V2_SESSION_READ_TIMEOUT_MS = 10_000;

async function sendV2WhoAmI(): Promise<Response> {
  return fetch("/api/v2/whoami", {
    credentials: "include",
    signal: AbortSignal.timeout(V2_SESSION_READ_TIMEOUT_MS),
  });
}

async function readV2WhoAmI(response: Response): Promise<V2WhoAmIResponse> {
  if (response.status !== 200) {
    // The status is part of the answer: the server's 401 is the definite "no
    // session", while a network fault, a timeout, a 5xx or a 429 says nothing
    // about the person's session (workspace AUTHENTICATION.md §6). A 401 that
    // carries the renewal signal is not signed out either; it keeps its code
    // so callers can tell it apart.
    const renewal =
      response.status === 401
        ? await sessionRenewalSignalOf(response, { viaGateway: false })
        : null;
    throw new ApiRequestError(`V2 whoami failed: ${response.status}`, {
      status: response.status,
      url: response.url,
      method: "GET",
      retryable:
        response.status === 429 || [502, 503, 504].includes(response.status),
      ...(renewal
        ? {
            code: SESSION_RENEWAL_ERROR_CODE,
            details: { reason: renewal.reason, renew_url: renewal.renewUrl },
          }
        : {}),
    });
  }
  return (await response.json()) as V2WhoAmIResponse;
}

/**
 * The authoritative session read. A 401 carrying the platform renewal signal
 * is not a signed-out answer: the shared renewal layer renews once (all
 * concurrent checks share it) and this read is replayed once. A second 401 is
 * the definite "no session"; every other failure stays a fault.
 * Only sign-in may take the early answer. After renewal a personal decision
 * must wait for the person to read and answer the question again.
 */
export async function getV2WhoAmI(
  purpose: "sign-in" | "recheck" | "decision" = "sign-in",
): Promise<V2WhoAmIResponse> {
  if (companion) {
    const response = await companionRequest("/api/v1/creation/context");
    if (!response.ok) return readV2WhoAmI(response);
    const { data } = await response.json();
    if (!data?.subject || !data?.creationScope || !data?.tenantId)
      throw new Error("Missing creation identity");
    return data;
  }
  const send =
    purpose === "sign-in"
      ? () => earlyReadOr("/api/v2/whoami", sendV2WhoAmI)
      : sendV2WhoAmI;
  return readV2WhoAmI(
    await fetchWithSessionRenewal(send, {
      viaGateway: false,
      url: "/api/v2/whoami",
      method: "GET",
      pendingMessage: tr("sessionRenewal.pending"),
      once: purpose === "decision",
    }),
  );
}

/**
 * One session read that never starts a renewal: the renewal's own probe and
 * the completion of a login exchange use it. Both ask about a cookie that just
 * changed, so it never takes the early answer of the page load.
 */
export async function probeV2WhoAmI(): Promise<V2WhoAmIResponse> {
  if (companion) return getV2WhoAmI("recheck");
  return readV2WhoAmI(await sendV2WhoAmI());
}

/**
 * True when the runtime serves no hosted sign-in at all: it mounts
 * /api/v2/auth/providers only with a configured provider (pkg/v2 Routes), so
 * its 404 is the server's own answer, not a fault worth repeating.
 */
export function isV2AuthProvidersNotServed(err: unknown): boolean {
  if (typeof err !== "object" || err === null) return false;
  return (err as { status?: unknown }).status === 404;
}

/**
 * True when a 401 is the platform renewal answer, required or pending: the
 * session is not gone, it waits for a renewal (workspace AUTHENTICATION.md §6,
 * "never a sign-in error").
 */
export function isV2WhoAmIRenewal(err: unknown): boolean {
  if (typeof err !== "object" || err === null) return false;
  if ((err as { status?: unknown }).status !== 401) return false;
  return (
    (err as { code?: unknown }).code === SESSION_RENEWAL_ERROR_CODE ||
    isSessionRenewalPending(err)
  );
}

/**
 * True only for a 401 that is neither renewal-required nor renewal-pending:
 * the server's definite "no session" answer.
 */
export function isV2WhoAmINoSession(err: unknown): boolean {
  if (typeof err !== "object" || err === null) return false;
  if ((err as { status?: unknown }).status !== 401) return false;
  return !isV2WhoAmIRenewal(err);
}

export async function getV2AuthProviders(): Promise<V2AuthProviderInfo[]> {
  const response = await earlyReadOr("/api/v2/auth/providers", () =>
    fetch("/api/v2/auth/providers", {
      credentials: "include",
      // A hang is a fault, not an answer: the caller repeats the read and must
      // not be held here forever.
      signal: AbortSignal.timeout(V2_SESSION_READ_TIMEOUT_MS),
    }),
  );
  if (!response.ok) {
    throw new ApiRequestError(`V2 auth providers failed: ${response.status}`, {
      status: response.status,
      url: response.url,
      method: "GET",
      retryable:
        response.status === 429 || [502, 503, 504].includes(response.status),
    });
  }
  const data = (await response.json()) as {
    providers?: V2AuthProviderInfo[];
  };
  return data.providers ?? [];
}

export async function loginWithLocalSession(
  email: string,
  password: string,
): Promise<LocalSessionLoginResponse> {
  return post<LocalSessionLoginResponse>("/api/v1/auth/login", {
    email,
    password,
  });
}

export async function logoutLocalSession(): Promise<void> {
  await post<{ ok: boolean }>("/api/v1/auth/logout").catch(() => undefined);
}

export async function getStackIdentitySettings(): Promise<StackIdentitySettingsResponse> {
  const res = await fetchApi<StackIdentitySettingsResponse>(
    "/api/v1/auth/stack-identity",
    {
      credentials: "include",
    },
  );
  return res.data;
}

/**
 * Apply one sync step with Cloud's record (null when Cloud has none). The
 * server owns the rules; the answer says whether to push the local copy.
 */
export async function syncStackIdentityStep(
  cloud: CloudStackIdentityV1 | null,
): Promise<StackIdentitySyncResponse> {
  const res = await fetchApi<StackIdentitySyncResponse>(
    "/api/v1/auth/stack-identity/sync",
    {
      method: "POST",
      body: JSON.stringify({ cloud }),
      credentials: "include",
    },
  );
  return res.data;
}

export async function updateStackIdentitySettings(
  identity: StackIdentity,
): Promise<StackIdentitySettingsResponse> {
  const res = await fetchApi<StackIdentitySettingsResponse>(
    "/api/v1/auth/stack-identity",
    {
      method: "PUT",
      body: JSON.stringify(identity),
      credentials: "include",
    },
  );
  return res.data;
}
