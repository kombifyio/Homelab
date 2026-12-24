/**
 * Whether the Companion panel inside Homelab is switched on: the person's own
 * choice for this app, separate from the desktop Companion on the PC (whose
 * `enabled` lives in the Companion itself) and from opening or minimising the
 * panel. Homelab has no general preferences API, so this follows the dashboard
 * preset (`dashboardPreset.svelte.ts`): kept on the device, keyed by the
 * signed-in owner. On unless the person switched it off.
 */
import { localAnswer } from "#lib/ai/local-answer.svelte.js";
import { authStore } from "#lib/stores/auth.svelte.js";
import { dashboardOwnerKey } from "#lib/stores/dashboardPreset.svelte.js";

const STORAGE_PREFIX = "homelab-companion-panel";

function storageKey(ownerKey: string): string {
  return `${STORAGE_PREFIX}:${ownerKey}`;
}

function readStored(ownerKey: string): boolean {
  try {
    return localStorage.getItem(storageKey(ownerKey)) !== "off";
  } catch {
    return true;
  }
}

class CompanionPanelPreference {
  #stored = $state<Record<string, boolean>>({});

  /** Whether the panel is switched on for the current owner. */
  get enabled(): boolean {
    const ownerKey = dashboardOwnerKey();
    return (
      this.#stored[ownerKey] ??
      (typeof localStorage === "undefined" ? true : readStored(ownerKey))
    );
  }

  set(enabled: boolean) {
    const ownerKey = dashboardOwnerKey();
    try {
      localStorage.setItem(storageKey(ownerKey), enabled ? "on" : "off");
    } catch {
      // Storage can be blocked; the choice still applies for this session.
    }
    this.#stored = { ...this.#stored, [ownerKey]: enabled };
  }
}

export const companionPanel = new CompanionPanelPreference();

/**
 * Where the panel can mount once the session check has run, before the
 * person's switch: `elsewhere` inside a frame or the Cloud-embedded mode (the
 * page around Homelab mounts its own Companion), `checking` while the session
 * is not confirmed, `no-account` in a Homelab without a kombify account
 * (kombify AI answers only an account, so every answer would fail) unless the
 * person chose a local answer, `here` otherwise. The layout mounts it only
 * `here`.
 */
export type CompanionPanelPlace =
  | "checking"
  | "elsewhere"
  | "here"
  | "no-account";

export function companionPanelPlace(input: {
  framed: boolean;
  mode: string;
}): CompanionPanelPlace {
  if (input.framed || input.mode === "saas-embedded") return "elsewhere";
  if (!authStore.isAuthenticated) return "checking";
  return authStore.withoutAccount && !localAnswer.active
    ? "no-account"
    : "here";
}
