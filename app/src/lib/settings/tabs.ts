// Homelab settings pages on KOMBIFY-DESIGN-SYSTEM-STANDARD.md §10.2, in the rail subpanel under
// Cloud's headings: Account (profile, notifications), Homelab (name & logo, look & language, the
// tool's own settings, local secrets) and AI & connections (agents, the desktop Companion, AI
// providers, Vault). The slug is the deep-link contract (`/settings?tab=<slug>`). `companion`
// exists only in the Windows client while it can show the desktop Companion (the native side
// answers the Companion bridge); `ai-providers` (the local AI runtimes this PC shares) only in the
// Windows client with the flag `local_ai_providers` on. Elsewhere both fall back to the profile.
// Where credentials live is the deployment's: a hosted install keeps them in the kombify Vault in
// Cloud (`vault`, a page that leads there), a self-hosted install without a kombify account in
// its own local store (`secrets`). Either slug opens the one this install has.

export const SETTINGS_TABS = [
  "account",
  "notifications",
  "identity",
  "design",
  "homelab",
  "agents",
  "companion",
  "ai-providers",
  "secrets",
  "vault",
] as const;

export type SettingsTabSlug = (typeof SETTINGS_TABS)[number];

const KNOWN = new Set<string>(SETTINGS_TABS);

/**
 * Canonical page for a `?tab=` value: unknown or missing falls back to the profile, and so do
 * `companion` and `ai-providers` while they are not available here. `vault` and `secrets` both
 * open the credential store this install has: the kombify Vault page when it is hosted
 * (`hostedVault`), else the local secrets.
 */
export function resolveSettingsTab(
  raw: string | null | undefined,
  companionAvailable = false,
  aiProvidersAvailable = false,
  hostedVault = false,
): SettingsTabSlug {
  const slug = (raw ?? "").trim().toLowerCase();
  if (slug === "companion" && !companionAvailable) return "account";
  if (slug === "ai-providers" && !aiProvidersAvailable) return "account";
  if (slug === "vault" || slug === "secrets") return hostedVault ? "vault" : "secrets";
  return KNOWN.has(slug) ? (slug as SettingsTabSlug) : "account";
}

export function settingsTabHref(slug: SettingsTabSlug): string {
  return slug === "account" ? "/settings" : `/settings?tab=${slug}`;
}

/** The local secrets of a self-hosted install, optionally opened at one of its parts. */
export function localSecretsHref(part?: "access" | "recovery"): string {
  return `${settingsTabHref("secrets")}${part ? `#${part}` : ""}`;
}
