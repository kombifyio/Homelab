import { isCancelledRequestError, parseApiError } from "#lib/api/errors.js";
import { getHomelab, type HomelabView } from "#lib/api/homelab.js";
import { getActiveWizardRun } from "#lib/api/wizardRuns.js";
import { readSectionCache, writeSectionCache } from "#lib/data/sectionCache.js";
import { authHandler } from "#lib/stores/authHandler.svelte.js";
import {
  CACHE_HOMELAB,
  CACHE_OPERATIONS,
  isTenantContextDenial,
  normalizeStackDashboardItem,
  withTimeout,
} from "../operations.js";
import type { DashboardOperations } from "../types.js";
import {
  loadCanonicalInventoryContext,
  loadOperationsContext,
  readCanonicalInventory,
} from "./context-reads.js";
import type { ControllerBookkeeping, DashboardLoaderHost } from "./host.js";

/**
 * Paint what we last saw before the network is even asked. Cached values are
 * a render accelerator, never an authority: load() revalidates them
 * immediately and overwrites whatever came back.
 */
export function seedDashboardFromCache(
  host: DashboardLoaderHost,
  bookkeeping: ControllerBookkeeping,
): void {
  const cachedHomelab = readSectionCache<HomelabView | null>(CACHE_HOMELAB);
  if (cachedHomelab) {
    host.homelab = cachedHomelab;
    host.deployments = (cachedHomelab?.kit_deployments ?? []).map(
      normalizeStackDashboardItem,
    );
    // Without this the cache was invisible: the sections stayed behind
    // their "not resolved yet" gate and the skeleton covered the very
    // content that had just been restored.
    host.homelabResolved = true;
  }
  const cachedOperations = readSectionCache<{
    deploymentKey: string;
    operations: DashboardOperations;
  }>(CACHE_OPERATIONS);
  if (cachedOperations?.operations && host.deployments.length > 0) {
    host.operations = cachedOperations.operations;
    bookkeeping.operationsDeploymentKey = cachedOperations.deploymentKey;
    host.operationsFromCache = true;
  }
}

export function clearLoadRetryTimer(
  host: DashboardLoaderHost,
  bookkeeping: ControllerBookkeeping,
): void {
  if (bookkeeping.loadRetryTimer) {
    clearTimeout(bookkeeping.loadRetryTimer);
    bookkeeping.loadRetryTimer = null;
  }
  host.loadRetryAt = null;
}

export function scheduleLoadRetry(
  host: DashboardLoaderHost,
  bookkeeping: ControllerBookkeeping,
): void {
  if (bookkeeping.loadRetryTimer) return;
  const delayMs = Math.min(5_000 * 2 ** bookkeeping.loadRetryAttempt, 30_000);
  bookkeeping.loadRetryAttempt += 1;
  host.loadRetryAt = Date.now() + delayMs;
  bookkeeping.loadRetryTimer = setTimeout(() => {
    bookkeeping.loadRetryTimer = null;
    void host.load();
  }, delayMs);
}

export async function loadDashboard(
  host: DashboardLoaderHost,
  bookkeeping: ControllerBookkeeping,
): Promise<void> {
  clearLoadRetryTimer(host, bookkeeping);
  host.loading = true;
  host.error = null;
  host.sessionRenewalRequired = false;
  host.sessionRenewalBodyKey = undefined;

  try {
    const timeoutMs = 8_000;
    const homelabPromise = withTimeout(getHomelab(), timeoutMs, "homelab");
    const activeRunPromise = withTimeout(
      getActiveWizardRun(),
      timeoutMs,
      "active wizard run",
    );
    // Only a homelab known to have no deployment has no inventory to show.
    const inventory =
      host.deployments.length > 0 || !host.homelabResolved
        ? readCanonicalInventory(bookkeeping)
        : null;
    // What needs the homelab starts with its last known deployments, or
    // with its answer, and again only when the answer names others.
    let sections: Promise<unknown> | null = null;
    let sectionsFor = "";
    const startSections = () => {
      const key = JSON.stringify([
        host.deployments.map((deployment) => deployment.id).sort(),
        host.homelab?.homelab?.identity_authority?.kit_deployment_id ?? "",
      ]);
      if (sections && sectionsFor === key) return sections;
      sectionsFor = key;
      if (host.deployments.length > 0) {
        void host.people.load(
          host.deployments,
          () => host.homelab?.homelab?.identity_authority,
        );
      }
      sections = Promise.all([
        loadOperationsContext(host, bookkeeping, host.deployments).finally(
          () => {
            host.operationsResolved = true;
          },
        ),
        loadCanonicalInventoryContext(host, bookkeeping, inventory),
      ]);
      return sections;
    };
    if (host.homelabResolved && host.deployments.length > 0) {
      void startSections();
    }

    // Publish each section the moment ITS request settles, so a fast list
    // is on screen while a slow one is still travelling. The awaited
    // allSettled below only drives the SHARED auth decision.
    void homelabPromise.then(
      (value) => {
        host.homelabResolved = true;
        host.homelab = value;
        host.deployments = (value?.kit_deployments ?? []).map(
          normalizeStackDashboardItem,
        );
        writeSectionCache(CACHE_HOMELAB, value);
        void startSections();
      },
      () => {},
    );

    const [homelabRes, activeRunRes] = await Promise.allSettled([
      homelabPromise,
      activeRunPromise,
    ]);

    // The loaders share one credential path; recover the session once
    // instead of surfacing several copies of the same auth failure.
    const rejections = [homelabRes, activeRunRes].filter(
      (result): result is PromiseRejectedResult => result.status === "rejected",
    );
    const authFailure = rejections.find(
      (result) => parseApiError(result.reason).isAuthError,
    );
    if (authFailure) {
      const outcome = await authHandler.handleUnauthorized(
        () => host.load(),
        undefined,
        authFailure.reason,
      );
      if (outcome === "reauth_required") host.sessionRenewalRequired = true;
      return;
    }
    const tenantDenied = rejections.find((result) =>
      isTenantContextDenial(result.reason),
    );
    if (tenantDenied) {
      host.sessionRenewalRequired = true;
      host.sessionRenewalBodyKey = "sessionRenewal.tenantContextMissing";
      return;
    }

    host.dataStale = false;
    if (homelabRes.status === "rejected") {
      const parsed = parseApiError(homelabRes.reason);
      if (host.homelabResolved) {
        host.dataStale = true;
      } else if (!host.error) {
        host.error = parsed.message;
      }
      // Keep the last owner-scoped homelab and its deployment IDs while a
      // refresh is unavailable. Clearing them would erase the aggregated
      // telemetry and falsely render the first-run empty state on a 429.
      if (!host.homelabResolved) {
        host.homelab = null;
        host.deployments = [];
      }
    }
    // success already published above
    // Same for the run banner: absent or unreadable simply means no banner.
    host.activeWizardRun =
      activeRunRes.status === "fulfilled" ? activeRunRes.value : null;

    // Without a homelab answer the last known deployments are still read.
    await startSections();
  } catch (err) {
    if (isCancelledRequestError(err)) return;
    const parsed = parseApiError(err);

    // Handle auth errors with the global handler
    if (parsed.isAuthError) {
      const outcome = await authHandler.handleUnauthorized(
        () => host.load(),
        undefined,
        err,
      );
      if (outcome === "reauth_required") host.sessionRenewalRequired = true;
      return;
    }

    host.error = parsed.message;
  } finally {
    host.loading = false;
    // A failed or stale load retries itself with backoff. Without this a
    // first load that lands in a deploy-cutover window left an empty page
    // forever: the 15 s refresh timer only arms once data exists.
    if (host.error || host.dataStale) {
      scheduleLoadRetry(host, bookkeeping);
    } else {
      bookkeeping.loadRetryAttempt = 0;
    }
  }
}

export async function refreshDashboardContext(
  host: DashboardLoaderHost,
  bookkeeping: ControllerBookkeeping,
): Promise<void> {
  if (bookkeeping.refreshInFlight) return;
  bookkeeping.refreshInFlight = true;
  try {
    // The canonical operations projection is mutation authority; each read
    // settles on its own so one outage never keeps another section stale.
    await Promise.allSettled([
      loadOperationsContext(host, bookkeeping, host.deployments),
      loadCanonicalInventoryContext(host, bookkeeping),
      getActiveWizardRun()
        .then((run) => {
          host.activeWizardRun = run;
        })
        .catch(() => {}),
    ]);
  } finally {
    bookkeeping.refreshInFlight = false;
  }
}

export async function refreshHomelabDeployments(
  host: Pick<DashboardLoaderHost, "homelab" | "deployments">,
): Promise<void> {
  try {
    const value = await getHomelab();
    host.homelab = value;
    host.deployments = (value?.kit_deployments ?? []).map(
      normalizeStackDashboardItem,
    );
  } catch {
    // The next refresh tries again; the header keeps what it showed.
  }
}

export async function refreshWizardRun(
  host: Pick<DashboardLoaderHost, "activeWizardRun">,
): Promise<void> {
  try {
    host.activeWizardRun = await getActiveWizardRun();
  } catch {
    // The next dashboard refresh retries; an unreadable run shows nothing.
  }
}
