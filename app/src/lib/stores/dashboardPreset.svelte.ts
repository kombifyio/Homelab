/**
 * The owner's dashboard preset. Homelab has no general preferences API, so
 * this follows the navigation preview shape setting (#2377) and stores the
 * choice on the device, keyed by the signed-in owner so two owners sharing a
 * browser keep their own choice.
 */
import { authStore } from "#lib/stores/auth.svelte.js";
import {
  DEFAULT_DASHBOARD_PRESET,
  effectivePreset,
  isDashboardPresetId,
  type DashboardPresetId,
} from "#lib/dashboard/presets.js";

const STORAGE_PREFIX = "homelab-dashboard-preset";

function storageKey(ownerKey: string): string {
  return `${STORAGE_PREFIX}:${ownerKey}`;
}

function readStored(ownerKey: string): DashboardPresetId {
  try {
    const value = localStorage.getItem(storageKey(ownerKey));
    return isDashboardPresetId(value) ? value : DEFAULT_DASHBOARD_PRESET;
  } catch {
    return DEFAULT_DASHBOARD_PRESET;
  }
}

/** The owner the choice belongs to: the Cloud subject, else this instance. */
export function dashboardOwnerKey(): string {
  return authStore.cloudUser?.sub?.trim() || "local";
}

class DashboardPresetStore {
  #stored = $state<Record<string, DashboardPresetId>>({});

  /** The preset to render for the current owner. */
  get current(): DashboardPresetId {
    const ownerKey = dashboardOwnerKey();
    const stored =
      this.#stored[ownerKey] ??
      (typeof localStorage === "undefined"
        ? DEFAULT_DASHBOARD_PRESET
        : readStored(ownerKey));
    return effectivePreset(stored, { ownerKey });
  }

  set(preset: DashboardPresetId) {
    const ownerKey = dashboardOwnerKey();
    try {
      localStorage.setItem(storageKey(ownerKey), preset);
    } catch {
      // Storage can be blocked; the choice still applies for this session.
    }
    this.#stored = { ...this.#stored, [ownerKey]: preset };
  }
}

export const dashboardPreset = new DashboardPresetStore();

/** How the multi-server Dashboard lists apps: per server, or all at once. */
export type DashboardAppView = "servers" | "apps";

const APP_VIEW_PREFIX = "homelab-dashboard-app-view";
const DEFAULT_APP_VIEW: DashboardAppView = "servers";

function isDashboardAppView(value: unknown): value is DashboardAppView {
  return value === "servers" || value === "apps";
}

function readStoredAppView(ownerKey: string): DashboardAppView {
  try {
    const value = localStorage.getItem(`${APP_VIEW_PREFIX}:${ownerKey}`);
    return isDashboardAppView(value) ? value : DEFAULT_APP_VIEW;
  } catch {
    return DEFAULT_APP_VIEW;
  }
}

class DashboardAppViewStore {
  #stored = $state<Record<string, DashboardAppView>>({});

  /** The app view to render for the current owner. */
  get current(): DashboardAppView {
    const ownerKey = dashboardOwnerKey();
    return (
      this.#stored[ownerKey] ??
      (typeof localStorage === "undefined"
        ? DEFAULT_APP_VIEW
        : readStoredAppView(ownerKey))
    );
  }

  set(view: DashboardAppView) {
    const ownerKey = dashboardOwnerKey();
    try {
      localStorage.setItem(`${APP_VIEW_PREFIX}:${ownerKey}`, view);
    } catch {
      // Storage can be blocked; the choice still applies for this session.
    }
    this.#stored = { ...this.#stored, [ownerKey]: view };
  }
}

export const dashboardAppView: {
  readonly current: DashboardAppView;
  set(view: DashboardAppView): void;
} = new DashboardAppViewStore();
