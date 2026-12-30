import { parseApiError } from "#lib/api/errors.js";
import {
  isCurrentCanonicalServer,
  listCanonicalServers,
} from "#lib/api/registry.js";
import { listCanonicalServices } from "#lib/api/services.js";
import { getStackOperations } from "#lib/api/stacks.js";
import { writeSectionCache } from "#lib/data/sectionCache.js";
import { tr, trn } from "#lib/i18n.svelte.js";
import {
  aggregateOperations,
  CACHE_OPERATIONS,
  uniqueMessages,
} from "../operations.js";
import type { StackDashboardItem } from "../types.js";
import type { ControllerBookkeeping, DashboardLoaderHost } from "./host.js";

export async function loadOperationsContext(
  host: DashboardLoaderHost,
  bookkeeping: ControllerBookkeeping,
  currentDeployments: StackDashboardItem[],
): Promise<void> {
  const read = ++bookkeeping.operationsReadsStarted;
  if (currentDeployments.length === 0) {
    host.operations = null;
    host.operationsFromCache = false;
    bookkeeping.operationsByDeployment.clear();
    bookkeeping.operationsDeploymentKey = "";
    host.operationsError = null;
    return;
  }
  const nextDeploymentKey = currentDeployments
    .map((deployment) => deployment.id)
    .sort()
    .join("\u0000");
  if (bookkeeping.operationsDeploymentKey !== nextDeploymentKey) {
    // A different set of deployments invalidates the aggregate, cached or
    // not: keeping it would attribute one homelab's servers to another.
    // This is also what discards a cached snapshot whose deployment set no
    // longer matches, since the seed restores that key alongside it.
    host.operations = null;
    host.operationsFromCache = false;
    bookkeeping.operationsDeploymentKey = nextDeploymentKey;
  }
  const currentDeploymentIds = new Set(
    currentDeployments.map((deployment) => deployment.id),
  );
  for (const deploymentId of bookkeeping.operationsByDeployment.keys()) {
    if (!currentDeploymentIds.has(deploymentId)) {
      bookkeeping.operationsByDeployment.delete(deploymentId);
    }
  }
  const results = await Promise.allSettled(
    currentDeployments.map(async (deployment) => ({
      deployment,
      payload: await getStackOperations(deployment.id),
    })),
  );
  if (
    read < bookkeeping.operationsReadShown ||
    bookkeeping.operationsDeploymentKey !== nextDeploymentKey
  ) {
    return;
  }
  for (const result of results) {
    if (result.status === "fulfilled") {
      bookkeeping.operationsByDeployment.set(
        result.value.deployment.id,
        result.value.payload,
      );
    }
  }
  const snapshots = currentDeployments.flatMap((deployment) => {
    const payload = bookkeeping.operationsByDeployment.get(deployment.id);
    return payload ? [{ deployment, payload }] : [];
  });
  if (snapshots.length === 0) {
    const failures = results.flatMap((result) =>
      result.status === "rejected" ? [parseApiError(result.reason)] : [],
    );
    const messages = failures.map((failure) => failure.message);
    host.operationsUnreachable =
      failures.length > 0 &&
      failures.every((failure) => failure.code === "upstream_unavailable");
    host.operationsError =
      uniqueMessages(messages) ||
      tr("ui.homelabDashboardPage.operationsDataIsNotAvailable");
    return;
  }
  bookkeeping.operationsReadShown = read;
  host.operations = aggregateOperations(
    snapshots,
    host.deployments,
    host.homelab,
    host.homelabName,
  );
  host.operationsFromCache = false;
  writeSectionCache(CACHE_OPERATIONS, {
    deploymentKey: nextDeploymentKey,
    operations: host.operations,
  });
  const rejected = results.filter(
    (result): result is PromiseRejectedResult => result.status === "rejected",
  );
  host.operationsUnreachable = false;
  host.operationsError =
    rejected.length > 0
      ? trn("ui.homelab.operationsNotLoaded", rejected.length)
      : null;
}

/** Servers and services need nothing from another read: they can start first. */
export function readCanonicalInventory(bookkeeping: ControllerBookkeeping) {
  return {
    read: ++bookkeeping.inventoryReadsStarted,
    results: Promise.allSettled([
      listCanonicalServers(),
      listCanonicalServices(),
    ]),
  };
}

export async function loadCanonicalInventoryContext(
  host: DashboardLoaderHost,
  bookkeeping: ControllerBookkeeping,
  started?: ReturnType<typeof readCanonicalInventory> | null,
): Promise<void> {
  if (host.deployments.length === 0) {
    // No read that is already on its way may fill the empty homelab.
    bookkeeping.inventoryReadShown = bookkeeping.inventoryReadsStarted + 1;
    host.canonicalServers = [];
    host.canonicalServices = [];
    host.canonicalInventoryUnavailable = false;
    host.canonicalInventoryResolved = false;
    return;
  }
  const { read, results } = started ?? readCanonicalInventory(bookkeeping);
  const [serverResult, serviceResult] = await results;
  if (read < bookkeeping.inventoryReadShown) return;
  bookkeeping.inventoryReadShown = read;
  host.canonicalInventoryUnavailable =
    serverResult.status === "rejected" || serviceResult.status === "rejected";
  host.canonicalInventoryResolved = !host.canonicalInventoryUnavailable;
  if (serverResult.status === "fulfilled") {
    host.canonicalServers = serverResult.value.filter(isCurrentCanonicalServer);
  }
  if (serviceResult.status === "fulfilled") {
    if (serverResult.status === "fulfilled") {
      const currentServerIds = new Set(
        host.canonicalServers.map((server) => server.id),
      );
      host.canonicalServices = serviceResult.value.filter(
        (service) =>
          service.target_kind !== "server" ||
          (typeof service.server_id === "string" &&
            service.server_id.length > 0 &&
            currentServerIds.has(service.server_id)),
      );
    } else {
      host.canonicalServices = serviceResult.value;
    }
  }
}
