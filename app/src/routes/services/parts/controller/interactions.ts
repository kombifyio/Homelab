import { goto } from "$app/navigation";
import { getServerAccess, type ServerAccess } from "#lib/api/server-access.js";
import type {
  CanonicalService,
  ServiceApplication,
} from "#lib/api/services.js";
import { tr } from "#lib/i18n.svelte.js";
import {
  openServiceUrl,
  type GovernedServiceAction,
} from "#lib/service-card-adapter.js";
import { containerTerminalTarget } from "#lib/services/application-access.js";
import {
  applicationCardActions,
  componentCardActions,
  runApplicationAction,
  runComponentAction,
  type ApplicationAction,
} from "#lib/services/application-actions.js";
import type {
  ServiceCardAction,
  ServiceDetailTab,
} from "@kombiverselabs/ui/service";
import type { PlacementActionCallbacks } from "../placement-projections.js";
import { servicesTabFrom } from "../types.js";
import {
  adoptInLocation,
  adoptTargetInLocation,
  clearAdoptInLocation,
  clearServiceInLocation,
  openAdoptInLocation,
  pushServiceInLocation,
  replaceTabInLocation,
  serviceIdFromLocation,
  sheetTabFromLocation,
} from "../url-links.js";
import type {
  ServicesControllerBookkeeping,
  ServicesInteractionHost,
} from "./host.js";

export function createPlacementCallbacks(
  host: ServicesInteractionHost,
): PlacementActionCallbacks {
  return {
    onActionError: (message) => {
      host.actionError = message;
    },
    onOpenServiceSheet: (serviceId) => host.openServiceSheet(serviceId),
    onCloseServiceSheet: () => host.closeServiceSheet(),
    onOpenMigration: (service) => host.openMigration(service),
    onOpenAdoptionDialog: (service, release) =>
      host.openAdoptionDialog(service, release),
    onOpenContainerTerminal: (runtime, serverName) =>
      void host.openContainerTerminal(runtime, serverName),
    onStartUnwind: (service) => void host.startUnwind(service),
  };
}

export function setActiveTabAction(
  host: ServicesInteractionHost,
  next: string,
): void {
  host.activeTab = servicesTabFrom(next);
  replaceTabInLocation(host.activeTab);
}

export function ensureServerAccessAction(
  host: ServicesInteractionHost,
  bookkeeping: ServicesControllerBookkeeping,
  serverId: string,
): void {
  if (!serverId || host.serverAccessById[serverId]) return;
  host.serverAccessById = { ...host.serverAccessById, [serverId]: "loading" };
  getServerAccess(serverId)
    .then((access) => {
      if (!bookkeeping.servicesPageActive) return;
      host.serverAccessById = {
        ...host.serverAccessById,
        [serverId]: access,
      };
    })
    .catch(() => {
      if (!bookkeeping.servicesPageActive) return;
      host.serverAccessById = {
        ...host.serverAccessById,
        [serverId]: "error",
      };
    });
}

export async function openContainerTerminalAction(
  host: ServicesInteractionHost,
  bookkeeping: ServicesControllerBookkeeping,
  getTerminalFactsOn: () => boolean,
  runtime: CanonicalService,
  serverName: string,
): Promise<void> {
  const target = containerTerminalTarget(runtime);
  if (!target) return;
  const cached = host.serverAccessById[target.serverId];
  let access: ServerAccess | null =
    cached && typeof cached === "object" ? cached : null;
  if (!access) {
    try {
      access = await getServerAccess(target.serverId);
      if (bookkeeping.servicesPageActive) {
        host.serverAccessById = {
          ...host.serverAccessById,
          [target.serverId]: access,
        };
      }
    } catch {
      // Nothing is cached: one failed read must not turn the server's
      // terminal off for the sheet and for the next attempt.
      host.actionError = tr("ui.appSheet.terminalOpenFailed");
      return;
    }
  }
  // With the Guard terminal shown, the service's own fact decides; before,
  // the server's application terminal.
  const opens = getTerminalFactsOn()
    ? access.application_terminal.available &&
      runtime.terminal?.available === true
    : access.application_terminal.available;
  if (!opens) {
    host.actionError = tr("ui.appSheet.terminalOpenFailed");
    return;
  }
  host.containerTerminal = { ...target, serverName };
}

export function closeContainerTerminalAction(
  host: ServicesInteractionHost,
): void {
  host.containerTerminal = null;
}

export function syncServiceSheetFromLocationAction(
  host: ServicesInteractionHost,
): void {
  // Going back leaves the review; it never stays open over another view.
  const target = adoptTargetInLocation(host.canonicalServices);
  host.adoptionService = target && !target.adoption?.stack_it ? target : null;
  if (host.adoptionService) host.releaseAdoption = false;
  host.detailServiceId = host.adoptionService ? null : serviceIdFromLocation();
  host.detailTab = sheetTabFromLocation();
}

export function openServiceSheetAction(
  host: ServicesInteractionHost,
  serviceId: string,
  tab: ServiceDetailTab = "overview",
): void {
  host.detailTab = tab;
  host.detailServiceId = serviceId;
  pushServiceInLocation(serviceId);
}

export function closeServiceSheetAction(host: ServicesInteractionHost): void {
  if (!host.detailServiceId) return;
  host.detailServiceId = null;
  clearServiceInLocation();
}

export function openAdoptionDialogAction(
  host: ServicesInteractionHost,
  service: CanonicalService,
  release: boolean,
): void {
  if (release || service.adoption?.stack_it) host.closeServiceSheet();
  // The backend offers Stack it only for an application without a standard.
  if (!release && service.adoption?.stack_it) {
    host.stackIt = { service, mode: "stack" };
    return;
  }
  host.adoptionService = service;
  host.releaseAdoption = release;
  if (release) return;
  // The review replaces the sheet in one step, also in the history.
  const fromSheet = host.detailServiceId === service.id;
  host.detailServiceId = null;
  if (!adoptInLocation()) openAdoptInLocation(service.id, fromSheet);
}

export function openStackedOriginalAction(
  host: ServicesInteractionHost,
  service: CanonicalService,
  mode: "restore_original" | "release_original",
): void {
  host.closeServiceSheet();
  host.stackIt = { service, mode };
}

export function closeStackItAction(host: ServicesInteractionHost): void {
  const service = host.stackIt?.service;
  host.stackIt = null;
  if (service) host.openServiceSheet(service.id, "operations");
}

export function closeAdoptionDialogAction(host: ServicesInteractionHost): void {
  const service = host.adoptionService;
  host.adoptionService = null;
  if (service && adoptInLocation()) {
    clearAdoptInLocation();
    host.detailTab = "operations";
    host.detailServiceId = service.id;
    return;
  }
  if (service) host.openServiceSheet(service.id, "operations");
}

/**
 * Owner approval is a real gate, not an implied checkbox: every governed
 * mutation asks before the POST creates its governed action card.
 */
export async function requestServiceActionAction(
  host: ServicesInteractionHost,
  service: CanonicalService,
  action: GovernedServiceAction,
): Promise<void> {
  host.actionError = null;
  if (action === "logs") host.openServiceSheet(service.id, "logs");
  const error = await runComponentAction(host.tracker, service, action);
  if (error) host.actionError = error;
}

export function cardActionsForRuntimeAction(
  host: ServicesInteractionHost,
  runtime: CanonicalService,
  accessUrl: string | undefined,
): ServiceCardAction[] {
  return componentCardActions(runtime, host.tracker, {
    onAction: (action) => void host.requestServiceAction(runtime, action),
    onAdopt: () => host.openAdoptionDialog(runtime, false),
    onOpen: accessUrl ? () => openServiceUrl({ url: accessUrl }) : undefined,
    onDetails: () => host.openServiceSheet(runtime.id),
  });
}

export async function requestApplicationActionAction(
  host: ServicesInteractionHost,
  application: ServiceApplication,
  action: ApplicationAction,
): Promise<void> {
  host.actionError = null;
  const error = await runApplicationAction(host.tracker, application, action);
  if (error) host.actionError = error;
}

export function cardActionsForApplicationAction(
  host: ServicesInteractionHost,
  application: ServiceApplication,
): ServiceCardAction[] {
  return applicationCardActions(application, host.tracker, {
    onLogs: (target) => void host.requestServiceAction(target, "logs"),
    onRun: (action) => void host.requestApplicationAction(application, action),
    onAdopt: (target) => host.openAdoptionDialog(target, false),
    onOpen: (url) => openServiceUrl({ url }),
    // The details action opens the same sheet as the board and the
    // Dashboard; the card's name stays the link to the full page.
    onDetails: () => {
      // Only a component the sheet can show opens it; otherwise the click
      // still reaches the application page.
      const component = application.components.find(
        (candidate) =>
          host.runtimeServiceRows.some((row) => row.id === candidate.id) ||
          host.registry.services.some((service) => service.id === candidate.id),
      );
      if (component) host.openServiceSheet(component.id);
      else
        void goto(
          `/services/${encodeURIComponent(application.application_id)}`,
        );
    },
  });
}
