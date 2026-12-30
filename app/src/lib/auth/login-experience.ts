import type { DeploymentMode } from "#lib/api/auth.js";
import {
  selfHostedOnboardingUrl,
  windowsLocalClientReturnUrl,
} from "#lib/client/windows-onboarding.js";
import { hasShellBridge } from "#lib/client/gateway-token-bridge.js";
import { withHostNavigation } from "#lib/embedded-navigation.js";

import { tr } from "#lib/i18n.svelte.js";
export type LoginExperience = "saas-auth0" | "self-hosted";
export const SAAS_MANUAL_LOGIN_QUERY = "logged_out=1";
export const SAAS_MANUAL_LOGOUT_QUERY = "manual=1&logged_out=1";
export const DEFAULT_AUTH_RETURN_TO = "/dashboard";
export const AUTH_SSO_PATH = "/auth/sso";
export const LOGIN_PATH = "/login";
export const V2_CLOUD_LOGIN_PATH = "/api/v2/auth/login";
const CONTROL_CHARS_RE = /[\u0000-\u001f\u007f]/;
export const auth0SessionCreationError = () =>
  tr("ui.loginExperience.kombifyCloudSignInCompleted");

export function resolveLoginExperience(options: {
  deploymentMode: DeploymentMode;
  embedded: boolean;
}): LoginExperience {
  if (options.embedded || options.deploymentMode === "saas") {
    return "saas-auth0";
  }

  return "self-hosted";
}

export function shouldAutoStartCloudLogin(options: {
  deploymentMode: DeploymentMode;
  embedded: boolean;
  cloudAuthUrl: string | null;
  hasError: boolean;
  manualLogin: boolean;
}): boolean {
  // Auth0 Universal Login is intentionally not frameable. Embedded callers
  // authenticate through the portal postMessage bridge and must never turn a
  // missing Homelab cookie into an Auth0 navigation inside the iframe.
  if (options.embedded) {
    return false;
  }

  if (resolveLoginExperience(options) !== "saas-auth0") {
    return false;
  }

  if (!options.cloudAuthUrl || options.hasError || options.manualLogin) {
    return false;
  }

  return true;
}

export function unauthenticatedEntryPath(options: {
  deploymentMode: DeploymentMode;
  embedded: boolean;
  hostNavigation?: boolean;
  windowsClient?: boolean;
  windowsLocal?: boolean;
  /** The page that asked for the sign-in. */
  returnTo?: string | null;
}): string {
  if (options.embedded) {
    const path = withAuthReturnTo("/login?embedded=true", options.returnTo);
    return options.hostNavigation ? withHostNavigation(path) : path;
  }
  if (resolveLoginExperience(options) === "saas-auth0") {
    return withAuthReturnTo("/login", options.returnTo);
  }
  // Windows desktop client only. The browser webapp never uses this chooser.
  if (options.windowsLocal) {
    return withAuthReturnTo(windowsLocalClientReturnUrl, options.returnTo);
  }
  if (options.windowsClient) {
    return selfHostedOnboardingUrl;
  }
  return withAuthReturnTo("/login", options.returnTo);
}

/** Carries the page to come back to through one step of the sign-in. */
export function withAuthReturnTo(
  path: string,
  returnTo: string | null | undefined,
): string {
  const target = sanitizeAuthReturnTo(returnTo);
  if (target === DEFAULT_AUTH_RETURN_TO) return path;
  return `${path}${path.includes("?") ? "&" : "?"}return_to=${encodeURIComponent(target)}`;
}

export function getPostLogoutRedirectPath(options: {
  deploymentMode: DeploymentMode;
  embedded: boolean;
  windowsLocal?: boolean;
}): string {
  if (resolveLoginExperience(options) === "saas-auth0") {
    return `/login?${SAAS_MANUAL_LOGOUT_QUERY}`;
  }

  return unauthenticatedEntryPath(options);
}

export function buildV2ProviderLogoutPath(options: {
  deploymentMode: DeploymentMode;
  nextPath: string;
}): string {
  // The shared V2 handler clears only the Homelab browser cookie. SaaS must
  // then traverse Auth0 Universal Login logout so the next visit cannot silently
  // reuse the upstream SSO session.
  const next =
    options.deploymentMode === "saas" ? "/auth/cloud-logout" : options.nextPath;
  return `/api/v2/auth/logout?next=${encodeURIComponent(next)}`;
}

export function isAuthSsoPath(pathname: string): boolean {
  const normalized = normalizeAuthPath(pathname);
  return (
    normalized === AUTH_SSO_PATH || normalized.startsWith(`${AUTH_SSO_PATH}/`)
  );
}

/**
 * Keep only a single unambiguous destination on the portal handoff.
 */
export function resolveSsoReturnTo(search: string, hash = ""): string {
  const fragment = new URLSearchParams(hash.replace(/^#/, ""));
  const query = new URLSearchParams(search);
  const values = [fragment, query].flatMap((params) =>
    params.getAll("return_url"),
  );
  return sanitizeAuthReturnTo(values.length === 1 ? values[0] : null);
}

export function currentAuthReturnTo(): string {
  if (typeof window === "undefined") {
    return DEFAULT_AUTH_RETURN_TO;
  }

  if (isAuthSsoPath(window.location.pathname)) {
    return resolveSsoReturnTo(window.location.search, window.location.hash);
  }

  if (isLoginPath(window.location.pathname)) {
    const query = new URLSearchParams(window.location.search);
    return sanitizeAuthReturnTo(query.get("return_to"));
  }

  return sanitizeAuthReturnTo(
    `${window.location.pathname}${window.location.search}`,
  );
}

export function sanitizeAuthReturnTo(raw: string | null | undefined): string {
  const fallback = DEFAULT_AUTH_RETURN_TO;
  const value = `${raw ?? ""}`.trim();
  if (!value || !value.startsWith("/") || value.startsWith("//")) {
    return fallback;
  }
  if (
    CONTROL_CHARS_RE.test(value) ||
    value.includes("\\") ||
    value.includes("://")
  ) {
    return fallback;
  }

  let parsed: URL;
  try {
    parsed = new URL(value, "https://homelab.local");
  } catch {
    return fallback;
  }

  if (parsed.origin !== "https://homelab.local") {
    return fallback;
  }

  const path = `${parsed.pathname}${parsed.search}`;
  // "/..//host" becomes "//host", another origin, only once it is resolved.
  if (path.startsWith("//") || isAuthEntryPath(parsed.pathname)) {
    return fallback;
  }

  return path;
}

/**
 * Keep an embedded SSO continuation available while the auth page is still
 * mounted. The root layout can switch its navigation branch after the portal
 * session is established, which may remount this page before the final goto.
 */
export function buildSsoContinuationPath(options: {
  returnTo: string | null | undefined;
  embedded: boolean;
  hostNavigation: boolean;
}): string {
  const params = new URLSearchParams();
  if (options.embedded) params.set("embedded", "true");
  if (options.hostNavigation) params.set("host_navigation", "true");
  params.set("return_url", sanitizeAuthReturnTo(options.returnTo));
  return `${AUTH_SSO_PATH}?${params.toString()}`;
}

export function buildCloudAuthRedirectURL(
  target: string,
  options: {
    origin?: string;
    returnTo?: string | null;
  } = {},
): string {
  const origin =
    options.origin ??
    (typeof window !== "undefined" ? window.location.origin : "");
  const url = origin
    ? new URL(target, origin)
    : new URL(target, "https://kombify.invalid");

  const isV2CloudLogin = url.pathname === V2_CLOUD_LOGIN_PATH;
  const isExactLoginPage =
    url.pathname === LOGIN_PATH && url.searchParams.get("logged_out") !== "1";

  if (
    (!origin || url.origin === new URL(origin).origin) &&
    (isV2CloudLogin || isExactLoginPage)
  ) {
    if (!url.searchParams.has("return_to")) {
      const targetReturnTo = sanitizeAuthReturnTo(
        options.returnTo ?? currentAuthReturnTo(),
      );
      if (isV2CloudLogin || targetReturnTo !== DEFAULT_AUTH_RETURN_TO) {
        url.searchParams.set("return_to", targetReturnTo);
      }
    }
    // The Windows client signs in through its own request (native login). A plain
    // navigation would reach the system browser without the state cookie this window
    // received, and the callback refuses it as `browser_mismatch`.
    if (isV2CloudLogin && hasShellBridge()) {
      url.searchParams.set("client", "windows");
      url.searchParams.set("open_browser", "1");
    }
  }

  return origin ? url.toString() : `${url.pathname}${url.search}`;
}

export function formatLoginError(raw: string | null | undefined): string {
  const value = `${raw ?? ""}`.trim();
  if (!value) return "";

  if (
    value === "callback_session_failed" ||
    value === "session_mint_failed" ||
    value === "session_create_failed" ||
    value === "session_cookie_failed" ||
    /callback.*session|session.*mint/i.test(value)
  ) {
    return auth0SessionCreationError();
  }

  return value;
}

function normalizeAuthPath(pathname: string): string {
  const trimmed = pathname.length > 1 ? pathname.replace(/\/+$/, "") : pathname;
  return (trimmed || "/").toLowerCase();
}

function isLoginPath(pathname: string): boolean {
  const normalized = normalizeAuthPath(pathname);
  return normalized === "/login" || normalized.startsWith("/login/");
}

function isAuthEntryPath(pathname: string): boolean {
  const normalized = normalizeAuthPath(pathname);
  return (
    normalized === "/" ||
    isLoginPath(normalized) ||
    isAuthSsoPath(normalized) ||
    normalized === "/auth/reauth-complete" ||
    normalized === "/auth/renew" ||
    normalized.startsWith("/auth/renew/") ||
    normalized === "/auth/logout" ||
    normalized === "/auth/cloud-logout" ||
    normalized === "/auth/cloud-link-complete" ||
    normalized === "/api/v1/auth" ||
    normalized.startsWith("/api/v1/auth/") ||
    normalized === "/api/v2/auth" ||
    normalized.startsWith("/api/v2/auth/")
  );
}
