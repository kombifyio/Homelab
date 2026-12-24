/**
 * Pure helpers for the standalone SaaS session-recovery ladder.
 *
 * Failure classification separates "the gateway token could not be minted
 * while the browser session is alive" (recoverable without user interaction)
 * from a genuinely dead session (full re-login). The loop guard persists one
 * automatic re-login round-trip per tab across the full-page redirect so the
 * app can silently repair the Auth0 SSO session without ever bouncing in a
 * loop.
 */
import { withSentry } from "#lib/observability/sentry-lazy.js";

export type AuthRecoveryOutcome =
  // Renewed in place; the caller's retry ran.
  | "recovered"
  // A full-page renewal round trip started.
  | "redirecting"
  // Renewal waits for the person's confirmation (they dismissed it); the
  // action stays pending, worded neutrally.
  | "reauth_required"
  // The origin refused the gateway decision. No call site treats this as
  // needing renewal, which is the point: renewing cannot fix it.
  | "origin_unverifiable";

export const AUTO_RELOGIN_MARKER_KEY = "homelab:auth:spa_gateway_login_at";
// One automatic re-login per tab per 5 minutes, matching the Cloud and CMO
// step-up guards.
export const AUTO_RELOGIN_TTL_MS = 5 * 60_000;
export const GATEWAY_LOGIN_REDIRECTING_CODE = "gateway_login_redirecting";

const AUTH0_SILENT_FAILURE_CODES = new Set([
  "login_required",
  "consent_required",
  "missing_refresh_token",
  "invalid_grant",
  // Staff MFA (kombify-require-staff-mfa, Gateway #890) refuses refresh
  // grants without a completed second factor. See STEP_UP_FAILURE_CODES.
  "mfa_required",
  "interaction_required",
]);

/**
 * Refusals that retrying the same refresh token can never fix: Auth0 wants a
 * second factor on the SSO session. gateway-auth stops silent refresh on
 * these and the next SPA login asks for the factor via MFA_STEP_UP_ACR_VALUES
 * (platform-jx5m6).
 */
const STEP_UP_FAILURE_CODES = new Set(["mfa_required", "interaction_required"]);

/** OIDC PAPE multi-factor policy; Auth0 challenges only the missing factor. */
export const MFA_STEP_UP_ACR_VALUES =
  "http://schemas.openid.net/pape/policies/2007/06/multi-factor";

export function isStepUpRequiredFailure(err: unknown): boolean {
  if (typeof err !== "object" || err === null) return false;
  const code = (err as { error?: unknown }).error;
  return typeof code === "string" && STEP_UP_FAILURE_CODES.has(code);
}

export function isSilentAuthFailure(err: unknown): boolean {
  if (typeof err !== "object" || err === null) return false;
  const candidate = err as {
    error?: unknown;
    message?: unknown;
    code?: unknown;
  };
  if (
    typeof candidate.error === "string" &&
    AUTH0_SILENT_FAILURE_CODES.has(candidate.error)
  ) {
    return true;
  }
  if (
    typeof candidate.code === "string" &&
    AUTH0_SILENT_FAILURE_CODES.has(candidate.code)
  ) {
    return true;
  }
  const message =
    err instanceof Error
      ? err.message.trim()
      : typeof candidate.message === "string"
        ? candidate.message.trim()
        : "";
  return AUTH0_SILENT_FAILURE_CODES.has(message);
}

/** The Windows client's shell has no device sign-in to mint the API token from. */
export const SHELL_TOKEN_UNAVAILABLE = "gateway_shell_token_unavailable";

export function isShellTokenUnavailable(err: unknown): boolean {
  return err instanceof Error && err.message === SHELL_TOKEN_UNAVAILABLE;
}

export function isGatewayLoginRedirecting(err: unknown): boolean {
  if (typeof err !== "object" || err === null) return false;
  const candidate = err as { code?: unknown; message?: unknown };
  if (candidate.code === GATEWAY_LOGIN_REDIRECTING_CODE) return true;
  const message =
    err instanceof Error
      ? err.message.trim()
      : typeof candidate.message === "string"
        ? candidate.message.trim()
        : "";
  return message === GATEWAY_LOGIN_REDIRECTING_CODE;
}

function storageOrNull(storage?: Storage): Storage | null {
  if (storage) return storage;
  if (typeof window === "undefined") return null;
  try {
    return window.sessionStorage;
  } catch {
    return null;
  }
}

/** True when no automatic re-login round-trip happened within the TTL. */
export function shouldAttemptAutoRelogin(
  now: number = Date.now(),
  storage?: Storage,
): boolean {
  const store = storageOrNull(storage);
  if (!store) return false;
  const raw = store.getItem(AUTO_RELOGIN_MARKER_KEY);
  if (!raw) return true;
  const markedAt = Number.parseInt(raw, 10);
  if (!Number.isFinite(markedAt)) return true;
  return now - markedAt > AUTO_RELOGIN_TTL_MS;
}

/** Record the automatic re-login attempt BEFORE navigating away. */
export function markAutoReloginAttempt(
  now: number = Date.now(),
  storage?: Storage,
): void {
  storageOrNull(storage)?.setItem(AUTO_RELOGIN_MARKER_KEY, String(now));
}

export function clearAutoReloginMarker(storage?: Storage): void {
  storageOrNull(storage)?.removeItem(AUTO_RELOGIN_MARKER_KEY);
}

/**
 * Called on every successful gateway-token acquisition. When a marker is
 * pending, the preceding automatic round-trip recovered the session: emit the
 * telemetry counterpart of `homelab_session_auto_relogin` and clear the
 * marker so a later incident gets a fresh automatic attempt.
 */
export function noteGatewayTokenSuccess(storage?: Storage): void {
  const store = storageOrNull(storage);
  if (!store) return;
  if (!store.getItem(AUTO_RELOGIN_MARKER_KEY)) return;
  store.removeItem(AUTO_RELOGIN_MARKER_KEY);
  withSentry((Sentry) => {
    Sentry.withScope((scope) => {
      scope.setTag("component", "auth_handler");
      scope.setTag("flow", "browser_reauth");
      scope.setTag("failure_class", "gateway_token");
      scope.setTag("recovery_rung", "auto_redirect");
      scope.setLevel("info");
      Sentry.captureMessage("homelab_session_auto_relogin_recovered");
    });
  });
}
