import { authStore } from "#lib/stores/auth.svelte.js";

const PUBLIC_PORTAL = "https://kombify.io";

/**
 * The Cloud origin this deployment names (`portal_url` of
 * `GET /api/v1/auth/mode`). Only `https:` is trusted, plus plain `http:` on
 * the local machine for development; anything else is the public portal.
 */
function portalOrigin(): string {
  const raw = authStore.portalUrl;
  if (!raw) return PUBLIC_PORTAL;
  try {
    const url = new URL(raw);
    if (url.protocol === "https:") return url.origin;
    const host = url.hostname.replace(/\.$/u, "");
    if (url.protocol === "http:" && (host === "localhost" || host === "127.0.0.1")) {
      return url.origin;
    }
  } catch {
    // not a URL: the public portal
  }
  return PUBLIC_PORTAL;
}

/**
 * A page of kombify Cloud, on the portal this deployment names, else the public portal. The path
 * must be absolute on that origin (one leading `/`); anything else opens the portal's start.
 */
export function cloudHref(path: string): string {
  const safePath =
    path.startsWith("/") && !path.startsWith("//") && !path.includes("\\")
      ? path
      : "/";
  return `${portalOrigin()}${safePath}`;
}

/** The kombify Vault lives in Cloud Settings (PLATFORM-ARCHITECTURE-TARGET.md). */
export function cloudVaultHref(): string {
  return cloudHref("/dashboard/settings?tab=vault");
}
