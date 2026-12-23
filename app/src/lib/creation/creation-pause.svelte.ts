/**
 * Homelab's create protection for the signed-in account, per managed provider,
 * region and offering. Admission enforces the pause on its own; this read lets
 * the creation flow say why creation is held (account pause or provider
 * capacity) and hold only the create action, while reading, stopping and
 * deleting existing servers stay available.
 */
import {
  getManagedCreationPause,
  type ManagedCreationPause,
  type ManagedServerLocation,
} from "#lib/api/stacks.js";
import type { ServerFit } from "#lib/api/unifier.js";
import type { ManagedProviderID, StackConfig } from "#lib/wizard/index.js";
import { managedOrderRegion } from "#lib/wizard/managed-locations.js";
import { isManagedProviderID } from "#lib/wizard/managed-providers.js";

export interface ManagedCreationScope {
  providerId: string;
  region: string;
  offeringId: string;
}

/** Whether provider-wide capacity or policy currently prevents creating new managed servers. */
export function isProviderUnavailable(
  pause: ManagedCreationPause | null,
): boolean {
  return pause?.provider_availability?.state === "unavailable";
}

/** Whether either per-account failure protection or provider availability holds creation. */
export function isManagedCreationHeld(
  pause: ManagedCreationPause | null,
): boolean {
  return (
    pause !== null && (pause.state !== "ready" || isProviderUnavailable(pause))
  );
}

const IONOS_STANDARD_MEMORY_OFFERING_ID = "ionos-cube-standard-memory";

/**
 * The provider, region and execution offering a managed create would use, or
 * null for any other server source. Pass a provider to read another one for the
 * same size.
 */
export function managedCreationScope(
  config: StackConfig,
  serverFit?: ServerFit,
  providerId: ManagedProviderID = config.providerId,
): ManagedCreationScope | null {
  if (config.serverProvisioning.mode !== "kombify-cloud" || !providerId)
    return null;
  const region = config.managedLocation
    ? managedOrderRegion(config.managedLocation, providerId)
    : providerId === "ionos"
      ? (config.ionosDatacenter ?? "")
      : "";
  let offeringId: string = config.runtimeOfferingId ?? "";
  // IONOS Standard can bind to Memory Cube S (8 GiB) for admitted workloads
  // such as full Immich; pass that execution offering so headroom checks 8 GiB.
  const effectiveStandard =
    providerId === "ionos" &&
    (offeringId === "" || offeringId === "monthly-runtime-standard");
  if (
    effectiveStandard &&
    serverFit?.provider_id === "ionos" &&
    serverFit.offering_id === "monthly-runtime-standard" &&
    (serverFit.template === "Memory Cube S" ||
      serverFit.sku === "Memory Cube S")
  ) {
    offeringId = IONOS_STANDARD_MEMORY_OFFERING_ID;
  }
  return { providerId, region, offeringId };
}

const scopeKey = (scope: ManagedCreationScope) =>
  `${scope.providerId}\u0000${scope.region}\u0000${scope.offeringId}`;

const MIN_RETRY_BACKOFF_MS = 15_000;
const MAX_RETRY_BACKOFF_MS = 60_000;

class ManagedCreationPauses {
  #states = $state<Record<string, ManagedCreationPause>>({});
  #inflight = new Map<string, Promise<void>>();
  #timers = new Map<string, ReturnType<typeof setTimeout>>();
  #watchers = new Map<string, number>();
  #errorBackoff = new Map<string, number>();

  /** The last read; null while unknown (admission still decides). */
  get(scope: ManagedCreationScope | null): ManagedCreationPause | null {
    return scope ? (this.#states[scopeKey(scope)] ?? null) : null;
  }

  /** Whether creating a server in this scope is held right now. */
  holds(scope: ManagedCreationScope | null): boolean {
    return isManagedCreationHeld(this.get(scope));
  }

  /**
   * Watch a scope while it is active in the UI, refreshing immediately and
   * cancelling any scheduled re-check once the caller unsubscribes.
   */
  watch(scope: ManagedCreationScope): () => void {
    const key = scopeKey(scope);
    this.#watchers.set(key, (this.#watchers.get(key) ?? 0) + 1);
    void this.refresh(scope);
    return () => {
      const next = (this.#watchers.get(key) ?? 1) - 1;
      if (next <= 0) {
        this.#watchers.delete(key);
        this.#clearTimer(key);
      } else {
        this.#watchers.set(key, next);
      }
    };
  }

  /** Read the scope again; a held scope is re-checked automatically while watched. */
  refresh(scope: ManagedCreationScope): Promise<void> {
    const key = scopeKey(scope);
    const running = this.#inflight.get(key);
    if (running) return running;
    const read = this.#read(scope, key).finally(() =>
      this.#inflight.delete(key),
    );
    this.#inflight.set(key, read);
    return read;
  }

  #clearTimer(key: string) {
    clearTimeout(this.#timers.get(key));
    this.#timers.delete(key);
  }

  #scheduleIfWatched(scope: ManagedCreationScope, key: string, waitMs: number) {
    if ((this.#watchers.get(key) ?? 0) <= 0) return;
    this.#clearTimer(key);
    this.#timers.set(
      key,
      setTimeout(() => void this.refresh(scope), Math.max(waitMs, 1_000)),
    );
  }

  async #read(scope: ManagedCreationScope, key: string) {
    this.#clearTimer(key);
    try {
      const pause = await getManagedCreationPause(
        scope.providerId,
        scope.region,
        scope.offeringId || undefined,
      );
      const existing = this.#states[key] ?? null;
      // A live capacity probe failure arrives as HTTP 200 with state="unknown"
      // and reason_code="provider_capacity_check_unavailable". Never let an
      // inconclusive probe silently lift a previously confirmed capacity hold,
      // even across an intervening per-account pause transition; keep the hold
      // visible and retry with bounded backoff until recovery is confirmed.
      if (
        pause.provider_availability?.state === "unknown" &&
        pause.provider_availability.reason_code ===
          "provider_capacity_check_unavailable" &&
        isProviderUnavailable(existing)
      ) {
        const preserved: ManagedCreationPause = {
          ...pause,
          provider_availability: existing!.provider_availability,
        };
        this.#states = { ...this.#states, [key]: preserved };
        const prev = this.#errorBackoff.get(key) ?? 0;
        const next = Math.min(
          prev > 0 ? prev * 2 : MIN_RETRY_BACKOFF_MS,
          MAX_RETRY_BACKOFF_MS,
        );
        this.#errorBackoff.set(key, next);
        const wait =
          pause.state !== "ready"
            ? Math.min(
                pause.state === "paused" &&
                  Number.isFinite(Date.parse(pause.retry_at ?? ""))
                  ? Math.max(Date.parse(pause.retry_at ?? "") - Date.now() + 1_000, 1_000)
                  : 15_000,
                next,
              )
            : next;
        this.#scheduleIfWatched(scope, key, wait);
        return;
      }
      this.#errorBackoff.delete(key);
      this.#states = { ...this.#states, [key]: pause };
      // A pause is read again when its cooldown ends; a create in flight or
      // being reconciled is read again until it settles; a capacity outage is
      // re-checked every minute while the wizard watches this scope.
      if (pause.state !== "ready") {
        const retryAt = Date.parse(pause.retry_at ?? "");
        const wait =
          pause.state === "paused" && Number.isFinite(retryAt)
            ? retryAt - Date.now() + 1_000
            : 15_000;
        this.#scheduleIfWatched(scope, key, wait);
      } else if (isProviderUnavailable(pause)) {
        const retryAt = Date.parse(pause.provider_availability?.retry_at ?? "");
        const wait = Number.isFinite(retryAt)
          ? Math.min(Math.max(retryAt - Date.now() + 1_000, 10_000), 60_000)
          : 60_000;
        this.#scheduleIfWatched(scope, key, wait);
      } else if (pause.provider_availability?.state === "unknown") {
        // A location other than the default stays closed until enough providers
        // confirm a free server, so an inconclusive answer is asked again.
        this.#scheduleIfWatched(scope, key, MAX_RETRY_BACKOFF_MS);
      }
    } catch {
      // Never silently lift a previously confirmed hold on a transient read
      // failure; keep the last known hold and retry with bounded backoff.
      const existing = this.#states[key] ?? null;
      if (isManagedCreationHeld(existing)) {
        const prev = this.#errorBackoff.get(key) ?? 0;
        const next = Math.min(
          prev > 0 ? prev * 2 : MIN_RETRY_BACKOFF_MS,
          MAX_RETRY_BACKOFF_MS,
        );
        this.#errorBackoff.set(key, next);
        this.#scheduleIfWatched(scope, key, next);
        return;
      }
      const { [key]: _dropped, ...rest } = this.#states;
      this.#states = rest;
    }
  }
}

export const managedCreationPauses = new ManagedCreationPauses();

/**
 * How many providers must confirm a free server before a location other than the
 * default is offered. The same reserve as `MinimumAvailableProviders` of the
 * runtime, so one full provider never ends new servers there.
 */
const MINIMUM_READY_PROVIDERS = 2;

/** The scopes that decide whether this location is open: every provider that builds there. */
export function managedLocationScopes(
  config: StackConfig,
  location: ManagedServerLocation,
): ManagedCreationScope[] {
  return Object.keys(location.provider_regions)
    .filter(isManagedProviderID)
    .map((provider) =>
      managedCreationScope({ ...config, managedLocation: location }, undefined, provider),
    )
    .filter((scope): scope is ManagedCreationScope => scope !== null);
}

/** Whether a server can be ordered here. The default location is always open and says itself when it is full. */
export function isManagedLocationOpen(
  config: StackConfig,
  location: ManagedServerLocation,
): boolean {
  if (location.default) return true;
  const ready = managedLocationScopes(config, location).filter((scope) => {
    const pause = managedCreationPauses.get(scope);
    return !isManagedCreationHeld(pause) && pause?.provider_availability?.state === "available";
  });
  return ready.length >= MINIMUM_READY_PROVIDERS;
}
