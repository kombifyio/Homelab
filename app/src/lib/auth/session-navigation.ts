import { portalOrigin } from "#lib/cloud-origin.js";
import { currentAuthReturnTo } from "#lib/auth/login-experience.js";
import { hasShellBridge } from "#lib/client/gateway-token-bridge.js";
import type { SessionRenewalKind } from "#lib/auth/session-renewal.svelte.js";

const ATTEMPT_KEY = "homelab:auth:portal-renewal-at";
const ATTEMPT_TTL_MS = 60_000;
let attempted = false;
let edited = false;
let route = "";
const blockers = new Set<() => boolean>();

/** A page can protect state that is not represented by a native form. */
export function protectSessionDraft(isDirty: () => boolean): () => void {
  blockers.add(isDirty);
  return () => {
    blockers.delete(isDirty);
  };
}

/** Input remains in memory until a person chooses another page. */
export function watchSessionDrafts(): () => void {
  const mark = (event: Event) => {
    const target = event.target;
    if (
      target instanceof Element &&
      target.matches(
        'input:not([type="search"]), textarea, select, [contenteditable="true"]',
      )
    )
      edited = true;
  };
  document.addEventListener("input", mark, true);
  document.addEventListener("change", mark, true);
  return () => {
    document.removeEventListener("input", mark, true);
    document.removeEventListener("change", mark, true);
  };
}

export function sessionNavigationChanged(): boolean {
  const next = window.location.pathname;
  if (next === route) return false;
  route = next;
  edited = false;
  return true;
}

export async function navigateForSessionRenewal(options: {
  kind: SessionRenewalKind;
  hosted: boolean;
  authModeConfirmed: boolean;
  portalUrl: string | null;
  renewUrl: string;
}): Promise<boolean> {
  if (attempted || edited || [...blockers].some((blocked) => blocked()))
    return false;
  if (
    options.kind === "session" &&
    (!options.authModeConfirmed ||
      hasShellBridge() ||
      (!options.hosted && window.location.hostname === "homelab.kombify.io"))
  )
    return false;
  const returnTo = currentAuthReturnTo();
  // Authentication entries never start another recovery while exchanging.
  if (window.location.pathname.startsWith("/auth/")) return false;
  let target: URL;
  if (options.kind === "session" && options.hosted) {
    const rawPortal =
      options.portalUrl ||
      (window.location.hostname === "homelab.kombify.io"
        ? portalOrigin()
        : null);
    if (!rawPortal) return false;
    let portal: URL;
    try {
      portal = new URL(rawPortal);
    } catch {
      return false;
    }
    const local =
      ["localhost", "127.0.0.1"].includes(portal.hostname) &&
      ["localhost", "127.0.0.1"].includes(window.location.hostname);
    if (
      !local &&
      (portal.protocol !== "https:" ||
        !["kombify.io", "app.kombify.io"].includes(portal.hostname) ||
        window.location.hostname !== "homelab.kombify.io")
    )
      return false;
    target = new URL("/auth/homelab-launch", portal.origin);
    target.searchParams.set("return_to", returnTo);
  } else {
    target = new URL(options.renewUrl, window.location.origin);
    if (target.origin !== window.location.origin) return false;
    target.searchParams.set("return_to", returnTo);
  }
  let previous: string | null;
  try {
    previous = window.sessionStorage.getItem(ATTEMPT_KEY);
    const raw = previous;
    const last = raw === null ? NaN : Number(raw);
    if (Number.isFinite(last) && Date.now() - last < ATTEMPT_TTL_MS)
      return false;
    // Persist before leaving. If storage is unavailable, fail closed on navigation.
    window.sessionStorage.setItem(ATTEMPT_KEY, String(Date.now()));
  } catch {
    return false;
  }
  attempted = true;
  if (options.kind === "gateway") {
    let started = false;
    try {
      const { startGatewayLogin } = await import("#lib/auth/gateway-auth.js");
      started = await startGatewayLogin({ returnTo });
      return started;
    } finally {
      // Reserve before authorization can leave; a declined or failed start
      // releases the reservation so this page can retry.
      if (!started) {
        attempted = false;
        if (previous === null) window.sessionStorage.removeItem(ATTEMPT_KEY);
        else window.sessionStorage.setItem(ATTEMPT_KEY, previous);
      }
    }
  }
  window.location.assign(target.toString());
  return true;
}
