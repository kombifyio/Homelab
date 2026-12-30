import { goto, pushState, replaceState } from "$app/navigation";
import type {
  RegistryService,
  ServiceRegistryPayload,
} from "#lib/api/registry.js";
import type {
  CanonicalService,
  ServiceApplication,
} from "#lib/api/services.js";
import { tr } from "#lib/i18n.svelte.js";
import type { InstalledUseCasesByStack } from "#lib/services/use-case-owner.js";
import type { ServiceDetailTab } from "@kombiverselabs/ui/service";
import { moveUnavailableReason } from "./move-helpers.js";
import { removalForService } from "./placement-projections.js";
import type { BoardMove, RuntimeServiceRow, ServicesTab } from "./types.js";

export function serviceIdFromLocation(): string | null {
  if (typeof location === "undefined") return null;
  return new URL(location.href).searchParams.get("service");
}

/** `?service=<id>&sheet=logs` deep-links straight into one sheet tab. */
export function sheetTabFromLocation(): ServiceDetailTab {
  if (typeof location === "undefined") return "overview";
  const sheet = new URL(location.href).searchParams.get("sheet");
  return sheet === "activity" || sheet === "logs" || sheet === "operations"
    ? sheet
    : "overview";
}

export function replaceTabInLocation(tab: ServicesTab) {
  const url = new URL(location.href);
  if (tab === "services") url.searchParams.delete("tab");
  else url.searchParams.set("tab", tab);
  void replaceState(url, {});
}

export function pushServiceInLocation(serviceId: string) {
  const url = new URL(location.href);
  url.searchParams.set("service", serviceId);
  url.searchParams.delete("adopt");
  void pushState(url, {});
}

export function clearServiceInLocation() {
  const url = new URL(location.href);
  url.searchParams.delete("service");
  url.searchParams.delete("sheet");
  url.searchParams.delete("adopt");
  void pushState(url, {});
}

/**
 * An application's address and its container are one service. A link that
 * still names the address opens that service.
 */
export function followJoinedAddressInLocation(
  canonicalServices: readonly CanonicalService[],
): string | null {
  const url = new URL(location.href);
  const id = url.searchParams.get("service");
  if (!id || canonicalServices.some((service) => service.id === id)) {
    return null;
  }
  const joined = canonicalServices.find(
    (service) => service.provenance.address_service_id === id,
  );
  if (!joined) return null;
  url.searchParams.set("service", joined.id);
  void replaceState(url, {});
  return joined.id;
}

/**
 * `?service=<id>&terminal=1` opens the service sheet with the container
 * terminal: the link kombify Cloud's service card uses.
 */
export function consumeTerminalDeepLink(
  runtimeServiceRows: readonly RuntimeServiceRow[],
): RuntimeServiceRow | undefined {
  const url = new URL(location.href);
  if (url.searchParams.get("terminal") !== "1") return undefined;
  const row = runtimeServiceRows.find(
    (candidate) => candidate.id === url.searchParams.get("service"),
  );
  url.searchParams.delete("terminal");
  void replaceState(url, {});
  return row;
}

/** The component `?service=<id>&adopt=1` opens "Stack it" for. */
export function adoptTargetInLocation(
  canonicalServices: readonly CanonicalService[],
): CanonicalService | undefined {
  if (!adoptInLocation()) return undefined;
  const id = serviceIdFromLocation();
  return canonicalServices.find(
    (service) => service.id === id && service.allowed_actions.includes("adopt"),
  );
}

/**
 * The open "Stack it" review has its own address: sign-in returns to it and
 * Back leaves it for the page it was opened on. Opened from the application's
 * own sheet it takes over that entry, so closing it leaves no second one.
 */
export function openAdoptInLocation(serviceId: string, fromSheet: boolean) {
  const url = new URL(location.href);
  url.searchParams.set("service", serviceId);
  url.searchParams.set("adopt", "1");
  url.searchParams.delete("sheet");
  void (fromSheet ? replaceState(url, {}) : pushState(url, {}));
}

/** The closed review leaves the application's own sheet at the same address. */
export function clearAdoptInLocation() {
  const url = new URL(location.href);
  url.searchParams.delete("adopt");
  void replaceState(url, {});
}

export const adoptInLocation = (): boolean =>
  new URL(location.href).searchParams.get("adopt") === "1";

/**
 * `?service=<id>&move=1`, `&remove=1` and `&release=1` run an action of the
 * application sheet from another screen (Dashboard, Apps): this page hosts
 * its dialogs and knows why one is refused.
 */
export function consumeApplicationActionDeepLink(params: {
  registry: ServiceRegistryPayload;
  boardMoves: Record<string, BoardMove>;
  canonicalServices: readonly CanonicalService[];
  serviceApplications: readonly ServiceApplication[];
  installedUseCases: InstalledUseCasesByStack | null;
  onActionError: (message: string) => void;
  onOpenAdoptionDialog: (service: CanonicalService, release: boolean) => void;
  onOpenMigration: (service: RegistryService) => void;
}) {
  const {
    registry,
    boardMoves,
    canonicalServices,
    serviceApplications,
    installedUseCases,
    onActionError,
    onOpenAdoptionDialog,
    onOpenMigration,
  } = params;
  const url = new URL(location.href);
  const id = url.searchParams.get("service");
  const wanted = (["move", "remove", "release"] as const).find(
    (name) => url.searchParams.get(name) === "1",
  );
  if (!wanted) return;
  for (const name of ["move", "remove", "release"]) {
    url.searchParams.delete(name);
  }
  void replaceState(url, {});
  const service = registry.services.find((candidate) => candidate.id === id);
  if (wanted === "release") {
    const target = canonicalServices.find(
      (candidate) =>
        candidate.id === id && candidate.adoption?.release_available,
    );
    if (target) onOpenAdoptionDialog(target, true);
    else onActionError(tr("ui.appSheet.reason.takeOut"));
    return;
  }
  if (!service) {
    onActionError(tr("ui.appSheet.reason.unavailable"));
    return;
  }
  if (wanted === "move") {
    const reason = moveUnavailableReason(registry, boardMoves, service);
    if (reason) onActionError(reason);
    else onOpenMigration(service);
    return;
  }
  const removal = removalForService({
    service,
    canonicalServices,
    serviceApplications,
    installedUseCases,
  });
  if (removal.disabledReason) onActionError(removal.disabledReason);
  else if (removal.href) void goto(removal.href);
}
