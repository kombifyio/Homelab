import { parseApiError } from "#lib/api/errors.js";
import { getMonitoringCockpit } from "#lib/api/monitoring.js";
import {
  listCanonicalServers,
  listServiceRegistry,
} from "#lib/api/registry.js";
import {
  listCanonicalServicesReport,
  listServiceApplicationsReport,
} from "#lib/api/services.js";
import {
  accountChange,
  recheckPageAccount,
} from "#lib/auth/account-change.svelte.js";
import { tr } from "#lib/i18n.svelte.js";
import {
  applyCockpitRefreshError,
  applyCockpitRefreshSuccess,
  beginCockpitRefresh,
} from "#lib/monitoring/cockpit-snapshot.js";
import { loadInstalledUseCases } from "#lib/services/use-case-owner.js";
import { activeMoveJobs, filterKeptBoardMoves } from "../move-helpers.js";
import type {
  ServicesControllerBookkeeping,
  ServicesLoaderHost,
} from "./host.js";

export async function loadRegistryManagement(
  host: ServicesLoaderHost,
): Promise<void> {
  host.loading = true;
  host.registryError = null;
  try {
    host.registry = await listServiceRegistry();
  } catch (err) {
    host.registryError =
      err instanceof Error
        ? err.message
        : tr("ui.services.serviceRegistryCouldNotBe");
  } finally {
    host.loading = false;
  }
}

export async function loadInventory(host: ServicesLoaderHost): Promise<void> {
  host.inventoryLoading = true;
  host.inventoryError = null;
  try {
    const [services, applications] = await Promise.all([
      listCanonicalServicesReport(),
      listServiceApplicationsReport(),
    ]);
    await recheckPageAccount();
    if (accountChange.leaving) return;
    host.canonicalServices = services.items;
    host.serviceApplications = applications.items;
    host.inventoryRejected = [...services.rejected, ...applications.rejected];
  } catch (err) {
    if (accountChange.leaving) return;
    host.canonicalServices = [];
    host.serviceApplications = [];
    host.inventoryRejected = [];
    host.inventoryError =
      err instanceof Error
        ? err.message
        : tr("ui.services.runtimeInventoryCouldNotBe");
    const problem = parseApiError(err);
    if (problem.isForbidden || problem.isNotFound) {
      await recheckPageAccount().catch(() => {});
    }
  } finally {
    host.inventoryLoading = false;
  }
}

/** Never fails the page: without it the columns keep their bare header. */
export async function loadCanonicalServers(
  host: ServicesLoaderHost,
): Promise<void> {
  try {
    host.canonicalServers = await listCanonicalServers();
  } catch {
    host.canonicalServers = [];
  }
}

/** Never fails the page: without it "Remove" opens the remove flow unselected. */
export async function loadUseCaseOwners(
  host: ServicesLoaderHost,
  bookkeeping: ServicesControllerBookkeeping,
): Promise<void> {
  const stackIds = [
    ...host.registry.kit_deployments.map((deployment) => deployment.id),
    ...host.serviceApplications.map(
      (application) => application.kit_deployment_id,
    ),
  ];
  if (stackIds.length === 0) return;
  const next = await loadInstalledUseCases(stackIds);
  if (bookkeeping.servicesPageActive) host.installedUseCases = next;
}

export async function loadServicesPage(
  host: ServicesLoaderHost,
  bookkeeping: ServicesControllerBookkeeping,
): Promise<void> {
  await Promise.allSettled([
    loadRegistryManagement(host),
    loadInventory(host),
    loadCanonicalServers(host),
  ]);
  void loadUseCaseOwners(host, bookkeeping);
}

export async function loadCockpit(
  host: ServicesLoaderHost,
  stackId: string,
): Promise<void> {
  const started = beginCockpitRefresh(host.cockpitState, stackId);
  host.cockpitState = started.state;
  try {
    const nextCockpit = await getMonitoringCockpit(stackId);
    const activeServerIDs = new Set(
      host.registry.servers
        .filter((server) => server.kit_deployment_id === stackId)
        .map((server) => server.id),
    );
    host.cockpitState = applyCockpitRefreshSuccess(
      host.cockpitState,
      started.request,
      nextCockpit,
      activeServerIDs,
    );
  } catch (err) {
    host.cockpitState = applyCockpitRefreshError(
      host.cockpitState,
      started.request,
      err,
    );
  }
}

async function readRegistryOnce(
  host: ServicesLoaderHost,
  bookkeeping: ServicesControllerBookkeeping,
): Promise<void> {
  if (!bookkeeping.servicesPageActive || accountChange.leaving) return;
  const changesAtStart = bookkeeping.registryChanges;
  const registryRead = listServiceRegistry()
    .then(async (nextRegistry) => {
      if (!bookkeeping.servicesPageActive || accountChange.leaving) return;
      await recheckPageAccount();
      if (!bookkeeping.servicesPageActive || accountChange.leaving) return;
      if (bookkeeping.registryChanges !== changesAtStart) {
        bookkeeping.registryRefreshAgain = true;
        return;
      }
      const after = activeMoveJobs(nextRegistry);
      const ended = activeMoveJobs(host.registry).some(
        (job) => !after.includes(job),
      );
      host.registry = nextRegistry;
      host.unwindFailures = {};
      const kept = filterKeptBoardMoves(host.boardMoves, nextRegistry);
      if (kept) host.boardMoves = kept;
      // A move or unwind job ended since the last read: read once more, so
      // the board shows what the end changed (APPLICATION-MOVE-UNWIND.md
      // section 10).
      if (ended) bookkeeping.registryRefreshAgain = true;
      if (host.selectedKitDeploymentId) {
        await loadCockpit(host, host.selectedKitDeploymentId);
      }
    })
    .catch(async (err) => {
      if (!bookkeeping.servicesPageActive || accountChange.leaving) return;
      const problem = parseApiError(err);
      if (problem.isForbidden || problem.isNotFound) {
        await recheckPageAccount().catch(() => {});
      }
    });
  const inventoryRefresh = Promise.all([
    listCanonicalServicesReport(),
    listServiceApplicationsReport(),
  ])
    .then(async ([nextServices, nextApplications]) => {
      if (!bookkeeping.servicesPageActive || accountChange.leaving) return;
      await recheckPageAccount();
      if (!bookkeeping.servicesPageActive || accountChange.leaving) return;
      host.canonicalServices = nextServices.items;
      host.serviceApplications = nextApplications.items;
      host.inventoryRejected = [
        ...nextServices.rejected,
        ...nextApplications.rejected,
      ];
    })
    .catch(async (err) => {
      if (!bookkeeping.servicesPageActive || accountChange.leaving) return;
      const problem = parseApiError(err);
      if (problem.isForbidden || problem.isNotFound) {
        await recheckPageAccount().catch(() => {});
      }
    });
  await Promise.allSettled([registryRead, inventoryRefresh]);
  // Keep each last-known-good surface independently; the next manual load can
  // surface an error without letting a legacy registry failure hide Inventory.
}

export function refreshRegistryQuietly(
  host: ServicesLoaderHost,
  bookkeeping: ServicesControllerBookkeeping,
): Promise<void> {
  bookkeeping.registryRefreshAgain = true;
  bookkeeping.registryRefresh ??= (async () => {
    try {
      while (
        bookkeeping.registryRefreshAgain &&
        bookkeeping.servicesPageActive &&
        !accountChange.leaving
      ) {
        bookkeeping.registryRefreshAgain = false;
        await readRegistryOnce(host, bookkeeping);
      }
    } finally {
      bookkeeping.registryRefresh = null;
    }
  })();
  return bookkeeping.registryRefresh;
}
