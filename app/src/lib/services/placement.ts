import type { CanonicalService } from "#lib/api/services.js";
import type {
  RegistryCatalogService,
  RegistryMoveIneligibleDestination,
  RegistryMoveWarning,
  RegistryServer,
  RegistryService,
} from "#lib/api/registry.js";
import type { StackOperationServer } from "#lib/api/stacks.js";
import type { ServerStatusAxes } from "@kombiverselabs/ui/server";
import type { ApplicationStatus, EntityAction } from "@kombiverselabs/ui/entity";
import type { ServiceStatusKind } from "@kombiverselabs/ui/service";
import { tr } from "#lib/i18n.svelte.js";

/** Capacity of one server for the Placement board, from the cockpit snapshot. */
export interface ServerCapacity {
  storageFree?: number;
  storageTotal?: number;
  storagePercent?: number;
  ramUsed?: number;
  ramTotal?: number;
  ramPercent?: number;
  source: "telemetry" | "capabilities" | "unknown";
}

export function cockpitServerFor(
  cockpitServers: StackOperationServer[],
  server: RegistryServer,
): StackOperationServer | undefined {
  return cockpitServers.find(
    (candidate) =>
      candidate.id === server.id ||
      candidate.id === server.worker_id ||
      candidate.hostname === server.hostname ||
      candidate.hostname === server.name,
  );
}

export function serverCapacity(
  opsServer: StackOperationServer | undefined,
): ServerCapacity {
  if (!opsServer) return { source: "unknown" };

  const diskPercent = opsServer.health?.disk_percent?.value;
  const ramPercent = opsServer.health?.memory_percent?.value;
  const diskTotal = Number(opsServer.capabilities?.disk_gb ?? 0);
  const ramTotalGb = Number(opsServer.capabilities?.ram_mb ?? 0) / 1024;

  if (diskTotal <= 0 && ramTotalGb <= 0) return { source: "unknown" };

  return {
    storageTotal: diskTotal > 0 ? Math.round(diskTotal) : undefined,
    storageFree:
      diskTotal > 0 && typeof diskPercent === "number"
        ? Number((diskTotal * (1 - diskPercent / 100)).toFixed(1))
        : undefined,
    storagePercent:
      typeof diskPercent === "number" ? Math.round(diskPercent) : undefined,
    ramTotal: ramTotalGb > 0 ? Number(ramTotalGb.toFixed(1)) : undefined,
    ramUsed:
      ramTotalGb > 0 && typeof ramPercent === "number"
        ? Number((ramTotalGb * (ramPercent / 100)).toFixed(1))
        : undefined,
    ramPercent:
      typeof ramPercent === "number" ? Math.round(ramPercent) : undefined,
    source:
      typeof diskPercent === "number" || typeof ramPercent === "number"
        ? "telemetry"
        : "capabilities",
  };
}

function serviceTypeLabel(
  service: RegistryCatalogService | RegistryService,
): string {
  return service.type.replace(/[-_]/g, " ");
}

export function serviceMeta(service: RegistryService): string {
  const meta = [serviceTypeLabel(service)];
  if (service.port) meta.push(`:${service.port}`);
  return meta.join(" · ");
}

/** Exactly the servers the backend admits as destination of this move. */
export function moveTargetsFor(
  servers: RegistryServer[],
  service: RegistryService,
): RegistryServer[] {
  const destinations = service.move?.destinations ?? [];
  return servers.filter((server) =>
    destinations.some(
      (destination) =>
        destination.server_id === server.id &&
        destination.kit_deployment_id === server.kit_deployment_id,
    ),
  );
}

/** Stable identity of a server within its StackKit deployment. */
export function placementServerKey(server: {
  id: string;
  kit_deployment_id?: string;
}): string {
  return JSON.stringify([server.kit_deployment_id ?? "", server.id]);
}

/** Blocked destinations keyed by deployment and server, with their reasons. */
export function ineligibleDestinationsByServer(
  service: RegistryService,
): Record<string, RegistryMoveIneligibleDestination> {
  const map: Record<string, RegistryMoveIneligibleDestination> = {};
  for (const entry of service.move?.ineligible_destinations ?? []) {
    if (entry.server_id) {
      map[
        placementServerKey({
          id: entry.server_id,
          kit_deployment_id: entry.kit_deployment_id,
        })
      ] = entry;
    }
  }
  return map;
}

/** Pre-flight warnings applicable to a specific destination server (or all destinations). */
export function moveWarningsFor(
  service: RegistryService,
  serverId?: string,
): RegistryMoveWarning[] {
  const warnings = service.move?.warnings ?? [];
  if (!serverId) return warnings;
  return warnings.filter(
    (warning) => !warning.server_id || warning.server_id === serverId,
  );
}

/** Blocked destination servers paired with their backend ineligibility reasons. */
export function blockedMoveTargetsFor(
  servers: RegistryServer[],
  service: RegistryService,
): { server: RegistryServer; entry: RegistryMoveIneligibleDestination }[] {
  const byServer = ineligibleDestinationsByServer(service);
  return servers.flatMap((server) => {
    if (
      server.id === service.server_id &&
      server.kit_deployment_id === service.kit_deployment_id
    ) {
      return [];
    }
    const entry =
      byServer[placementServerKey(server)] ??
      byServer[placementServerKey({ id: server.id })];
    return entry ? [{ server, entry }] : [];
  });
}

/** Statuses in which a service has no address a person can open. */
const CLOSED_STATUSES = [
  "unknown",
  "migrating",
  "deploying",
  "pending_verification",
  "archived",
  "pending",
  "adopting",
  "stopped",
  "offline",
];

export function serviceAccessEnabled(
  service: RegistryService,
  migrating: boolean,
): boolean {
  if (!service.url || migrating) return false;
  return !CLOSED_STATUSES.includes(service.status.toLowerCase());
}

const STATUS_TONE: Partial<
  Record<ServiceStatusKind, ApplicationStatus["tone"]>
> = {
  running: "ok",
  degraded: "warn",
  pending: "warn",
  migrating: "warn",
  update: "warn",
  error: "error",
  stopped: "off",
  frozen: "off",
};

/**
 * The lamp and word of a board row. An unknown status has no tone: the row
 * draws a hollow lamp instead of claiming a state.
 */
export function placementRowStatus(
  status: ServiceStatusKind,
  label?: string,
): ApplicationStatus | undefined {
  const tone = STATUS_TONE[status];
  if (!tone) return undefined;
  return { tone, label: label ?? tr(`ui.serviceCards.status.${status}`) };
}

/** One application row on the Placement board, resolved by the page. */
export interface PlacementCard {
  key: string;
  service: RegistryService;
  name: string;
  /** The application's logo; without it the row draws its monogram. */
  logoUrl?: string;
  /** Where the application opens, when it has a reachable address. */
  openHref?: string;
  status: ServiceStatusKind;
  /** Status word in place of the status's own, e.g. a running unwind. */
  statusLabel?: string;
  canMove: boolean;
  /** Deployment/server keys this card may be dropped on; empty when it cannot move. */
  moveTargetKeys: string[];
  /** Blocked destinations keyed by deployment and server, with structured reasons. */
  ineligibleByServerKey?: Record<string, RegistryMoveIneligibleDestination>;
  migrating: boolean;
  migrationMessage: string;
  /** The application's shown move (registry move_status), if it has one. */
  moveStatus?: PlacementMoveStatus;
  /** The row's "…" menu: Move to…, Details, Remove, each enabled or with its reason. */
  menu: EntityAction[];
  onDetails: () => void;
}

/** How a card shows its move, and the "Start it here again" offer. */
export interface PlacementMoveStatus {
  tone: "active" | "outcome" | "unwindable" | "support";
  /** The backend reports can_unwind for this move. */
  unwind: boolean;
  submitting: boolean;
  /** A failed "Start it here again", until the next registry read. */
  failure: string;
  onunwind: () => void;
}

/** One server column on the Placement board. */
export interface PlacementColumn {
  server: RegistryServer;
  capacity: ServerCapacity;
  cards: PlacementCard[];
  /** Containers on this server that are not part of the homelab yet. */
  unmanaged: UnmanagedCard[];
  /** The canonical status axes, when the server registry knows the server. */
  axes?: ServerStatusAxes;
  /** The server's detail route. */
  href?: string;
  /** Where the server runs, in the owner's words. */
  facts?: string[];
  /** The creation wizard adding use cases to this server. */
  addUseCasesHref: string;
}

/**
 * One container on its server that is not part of the homelab yet. Dropping
 * it on the homelab area of its own server, or "Add to my homelab" in its
 * menu, opens the adoption flow; it can move once it is part of the homelab.
 */
export interface UnmanagedCard {
  key: string;
  runtime: CanonicalService;
  name: string;
  logoUrl?: string;
  openHref?: string;
  status: ServiceStatusKind;
  /** The backend admits adding this container to the homelab now. */
  canStack: boolean;
  /** Already added; the stopped original is kept until its retention ends. */
  stacked: boolean;
  /** "Add to my homelab" and Details, each enabled or with its reason. */
  menu: EntityAction[];
  onDetails: () => void;
}

/** A unit of a server's operating system that is no app the homelab knows. */
export function isHostUnit(
  service: Pick<CanonicalService, "service_key" | "application_key">,
): boolean {
  return (
    service.service_key.startsWith("systemd/") &&
    ["", "system"].includes(service.application_key ?? "")
  );
}

/**
 * One row per application for the board: StackKits reports every container of
 * an application, and they move, open and restart together. The row that
 * carries the address speaks for the others, else the one that can move. A row
 * with an address or a move of its own is another application under the same
 * key and keeps its card, as do services of no application.
 */
export function applicationsOnBoard(
  services: readonly RegistryService[],
): RegistryService[] {
  const weight = (service: RegistryService) =>
    service.url ? 2 : service.move ? 1 : 0;
  const together = (a: RegistryService, b: RegistryService) =>
    a.application_key === b.application_key &&
    a.management_state === b.management_state &&
    (a.url && b.url
      ? a.url === b.url
      : !a.move || !b.move || a.move.workload_ref === b.move.workload_ref);
  const cards: RegistryService[] = [];
  for (const service of services) {
    const at =
      service.application_key && service.application_key !== "system"
        ? cards.findIndex((card) => together(card, service))
        : -1;
    if (at < 0) cards.push(service);
    else if (weight(service) > weight(cards[at]!)) cards[at] = service;
  }
  return cards;
}

/** Containers of one server outside the homelab; own applications excluded. */
export function unmanagedOn(
  services: CanonicalService[],
  serverId: string,
): CanonicalService[] {
  return services.filter(
    (service) =>
      service.server_id === serverId &&
      service.management_state === "observed" &&
      !isHostUnit(service) &&
      !service.own_application &&
      service.adoption?.stack_it?.state !== "released",
  );
}
