import { hasActiveMigrations } from "../move-helpers.js";
import {
  adoptInLocation,
  adoptTargetInLocation,
  clearAdoptInLocation,
  consumeApplicationActionDeepLink,
  consumeTerminalDeepLink,
  followJoinedAddressInLocation,
} from "../url-links.js";
import type {
  ServicesControllerBookkeeping,
  ServicesLifecycleHost,
} from "./host.js";
import { loadCockpit, loadServicesPage } from "./loaders.js";
import { pollBoardMoves } from "./moves.js";

export function syncSelectedServerAction(host: ServicesLifecycleHost): void {
  const selectedServer = host.registry.servers.find(
    (server) => server.id === host.selectedServerId,
  );
  const targetServer =
    selectedServer ??
    host.registry.servers.find(
      (server) => server.kit_deployment_id === host.selectedKitDeploymentId,
    ) ??
    host.registry.servers[0];
  host.selectedServerId = targetServer?.id ?? "";
  host.selectedKitDeploymentId =
    targetServer?.kit_deployment_id ??
    host.registry.kit_deployments[0]?.id ??
    "";
}

export function syncCockpitAction(host: ServicesLifecycleHost): void {
  if (
    host.selectedKitDeploymentId &&
    host.selectedKitDeploymentId !== host.cockpitState.stackId
  ) {
    void loadCockpit(host, host.selectedKitDeploymentId);
  }
}

export function syncDetailTerminalAccessAction(
  host: ServicesLifecycleHost,
): void {
  if (host.detailOpen && host.detailTerminal) {
    host.ensureServerAccess(host.detailTerminal.serverId);
  }
}

function applyInitialDeepLinks(host: ServicesLifecycleHost): void {
  const joinedId = followJoinedAddressInLocation(host.canonicalServices);
  if (joinedId) host.detailServiceId = joinedId;
  if (!host.inventoryError) {
    const adoptTarget = adoptTargetInLocation(host.canonicalServices);
    // Only a review in place keeps this address; anything else is its sheet.
    if (adoptInLocation() && (!adoptTarget || adoptTarget.adoption?.stack_it)) {
      clearAdoptInLocation();
      host.syncServiceSheetFromLocation();
    }
    if (adoptTarget) host.openAdoptionDialog(adoptTarget, false);
  }
  const terminalRow = consumeTerminalDeepLink(host.runtimeServiceRows);
  if (terminalRow) {
    void host.openContainerTerminal(
      terminalRow.runtime,
      terminalRow.runtimeTargetName,
    );
  }
  consumeApplicationActionDeepLink({
    registry: host.registry,
    boardMoves: host.boardMoves,
    canonicalServices: host.canonicalServices,
    serviceApplications: host.serviceApplications,
    installedUseCases: host.installedUseCases,
    onActionError: (message) => {
      host.actionError = message;
    },
    onOpenAdoptionDialog: host.openAdoptionDialog,
    onOpenMigration: host.openMigration,
  });
}

export function mountServicesController(
  host: ServicesLifecycleHost,
  bookkeeping: ServicesControllerBookkeeping,
): () => void {
  bookkeeping.servicesPageActive = true;
  host.tracker.start();
  const params = new URLSearchParams(window.location.search);
  const kitDeploymentId = params.get("kit_deployment_id");
  if (kitDeploymentId) host.selectedKitDeploymentId = kitDeploymentId;
  host.syncServiceSheetFromLocation();
  window.addEventListener("popstate", host.syncServiceSheetFromLocation);
  void loadServicesPage(host, bookkeeping).then(() => {
    if (!bookkeeping.servicesPageActive) return;
    applyInitialDeepLinks(host);
  });
  const interval = setInterval(() => {
    if (hasActiveMigrations(host.registry, host.boardMoves)) {
      void pollBoardMoves(host, bookkeeping);
      if (!bookkeeping.registryRefresh) void host.refreshRegistryQuietly();
    }
    if (host.tracker.hasActiveJobs() || host.tracker.hasConverging()) {
      void host.tracker.tick();
    }
  }, 3000);
  return () => {
    bookkeeping.servicesPageActive = false;
    host.tracker.stop();
    window.removeEventListener("popstate", host.syncServiceSheetFromLocation);
    clearInterval(interval);
  };
}
