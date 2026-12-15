import { authStore } from "#lib/stores/auth.svelte.js";

import { portalOrigin } from "./cloud-origin.js";

/**
 * A page of kombify Cloud, on the portal this deployment names, else the public portal. The path
 * must be absolute on that origin (one leading `/`); anything else opens the portal's start.
 */
export function cloudHref(path: string): string {
  const safePath =
    path.startsWith("/") && !path.startsWith("//") && !path.includes("\\")
      ? path
      : "/";
  return `${portalOrigin(authStore.portalUrl)}${safePath}`;
}

/** The kombify Vault lives in Cloud Settings (PLATFORM-ARCHITECTURE-TARGET.md). */
export function cloudVaultHref(): string {
  return cloudHref("/dashboard/settings?tab=vault");
}
