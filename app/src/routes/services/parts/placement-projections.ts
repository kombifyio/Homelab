import type { MonitoringCockpitPayload } from "#lib/api/monitoring.js";
import type {
  CanonicalServer,
  RegistryServer,
  RegistryService,
  ServiceRegistryPayload,
} from "#lib/api/registry.js";
import type {
  CanonicalService,
  ServiceApplication,
} from "#lib/api/services.js";
import { terminalFactText } from "#lib/components/server-access/terminal-facts.js";
import {
  applicationEntryUrl,
  offeringPlacement,
} from "#lib/dashboard/homelab-model.js";
import { tr, type MessageKey } from "#lib/i18n.svelte.js";
import { canonicalServerAxes } from "#lib/server-card-adapter.js";
import { placeUseCasesHref, serverDetailHref } from "#lib/server-links.js";
import { serviceCardLogo, serviceOpenUrl } from "#lib/service-card-adapter.js";
import { containerTerminalTarget } from "#lib/services/application-access.js";
import {
  adoptionDeniedReason,
  adoptionUnavailableReason,
  applicationActions,
  type AppAction,
} from "#lib/services/application-actions.js";
import { applicationOwnership } from "#lib/services/application-card.js";
import {
  columnsWithoutLifted,
  partitionPlacementBoard,
} from "#lib/services/placement-classes.js";
import {
  applicationsOnBoard,
  cockpitServerFor,
  ineligibleDestinationsByServer,
  isHostUnit,
  moveTargetsFor as moveTargetsAmong,
  placementServerKey,
  serverCapacity,
  unmanagedOn,
  type PlacementCard,
  type PlacementColumn,
  type UnmanagedCard,
} from "#lib/services/placement.js";
import type { ServiceActionTracker } from "#lib/services/service-action-tracker.svelte.js";
import {
  applicationRemoval,
  type ApplicationRemoval,
  type InstalledUseCasesByStack,
} from "#lib/services/use-case-owner.js";
import type { EntityAction, EntityIcon } from "@kombiverselabs/ui/entity";
import { ArrowRightLeft, Info, Layers, Trash2 } from "@lucide/svelte";
import {
  applicationOf,
  buildRowAction,
  canonicalServerFor,
  serviceCardStatus,
} from "./inventory-projections.js";
import {
  applicationLabel,
  boardStatusLabel,
  canMoveApplication,
  getMigrationMessage,
  isServiceMigrating,
  moveStatusFor,
  moveUnavailableReason,
  serviceAccessEnabled,
} from "./move-helpers.js";
import type {
  BoardMove,
  PlacementClassViewData,
  RuntimeServiceRow,
  ServerAccessEntry,
} from "./types.js";

export interface PlacementActionCallbacks {
  onActionError: (message: string | null) => void;
  onOpenServiceSheet: (serviceId: string) => void;
  onCloseServiceSheet: () => void;
  onOpenMigration: (service: RegistryService) => void;
  onOpenAdoptionDialog: (service: CanonicalService, release: boolean) => void;
  onOpenContainerTerminal: (
    runtime: CanonicalService,
    serverName: string,
  ) => void;
  onStartUnwind: (service: RegistryService) => void;
}

export interface PlacementActionContext {
  registry: ServiceRegistryPayload;
  boardMoves: Record<string, BoardMove>;
  canonicalServices: readonly CanonicalService[];
  serviceApplications: readonly ServiceApplication[];
  installedUseCases: InstalledUseCasesByStack | null;
  serverAccessById: Record<string, ServerAccessEntry>;
  terminalFactsOn: boolean;
  tracker: ServiceActionTracker;
  callbacks: PlacementActionCallbacks;
}

/** What "Remove" does for this application: a link, or why it cannot. */
export function removalForService(params: {
  service: RegistryService;
  canonicalServices: readonly CanonicalService[];
  serviceApplications: readonly ServiceApplication[];
  installedUseCases: InstalledUseCasesByStack | null;
}): ApplicationRemoval {
  const { service, canonicalServices, serviceApplications, installedUseCases } =
    params;
  const runtime = service.id
    ? canonicalServices.find((candidate) => candidate.id === service.id)
    : undefined;
  const application = service.id
    ? serviceApplications.find((candidate) =>
        candidate.components.some((component) => component.id === service.id),
      )
    : undefined;
  const ownership = application
    ? applicationOwnership({
        components: runtime
          ? application.components.map((component) =>
              component.id === runtime.id ? runtime : component,
            )
          : application.components,
      })
    : (runtime?.management_state ?? service.management_state);
  if (ownership !== "managed" && ownership !== "mixed") {
    return { disabledReason: tr("ui.appSheet.reason.addFirst") };
  }
  return applicationRemoval({
    stackId: service.kit_deployment_id,
    identities: [
      service.move?.use_case,
      service.move?.workload_ref,
      service.application_key,
      runtime?.application_key,
      service.name,
    ],
    installed: installedUseCases,
    ownApplicationHref:
      runtime?.own_application && application
        ? `/services/${encodeURIComponent(application.application_id)}`
        : undefined,
  });
}

/** The one action list of an application, as this page can run it. */
export function buildAppActionsFor(
  ctx: PlacementActionContext,
  members: readonly CanonicalService[],
  service?: RegistryService,
): AppAction[] {
  const {
    registry,
    boardMoves,
    canonicalServices,
    serviceApplications,
    installedUseCases,
    serverAccessById,
    terminalFactsOn,
    tracker,
    callbacks,
  } = ctx;
  const lead = members[0];
  if (!lead) return [];
  const removal = service
    ? removalForService({
        service,
        canonicalServices,
        serviceApplications,
        installedUseCases,
      })
    : undefined;
  const adoptable = members.find((member) =>
    member.allowed_actions.includes("adopt"),
  );
  const releasable = members.find(
    (member) => member.adoption?.release_available,
  );
  const terminalMember = members.find((member) =>
    containerTerminalTarget(member),
  );
  const access = terminalMember?.server_id
    ? serverAccessById[terminalMember.server_id]
    : undefined;
  const terminalReason = !terminalMember
    ? undefined
    : access === "error"
      ? tr("ui.serverAccessActions.terminalAccessIsUnavailable")
      : typeof access === "object" && !access.application_terminal.available
        ? terminalFactText(access.application_terminal.reason) ||
          tr("ui.serverAccessActions.terminalAccessIsUnavailable")
        : terminalFactsOn &&
            terminalMember.terminal &&
            !terminalMember.terminal.available
          ? terminalFactText(terminalMember.terminal.reason) ||
            tr("ui.serverAccessActions.terminalAccessIsUnavailable")
          : undefined;
  return applicationActions({
    members,
    tracker,
    handlers: {
      onResult: (failure) => callbacks.onActionError(failure),
      onCopyFailed: () => callbacks.onActionError(tr("ui.nodeRow.copyFailed")),
      terminal: terminalMember
        ? {
            reason: terminalReason,
            onSelect: () =>
              callbacks.onOpenContainerTerminal(
                terminalMember,
                registry.servers.find(
                  (server) => server.id === terminalMember.server_id,
                )?.name ??
                  terminalMember.server_id ??
                  "",
              ),
          }
        : undefined,
      move: {
        reason: service
          ? moveUnavailableReason(registry, boardMoves, service)
          : tr("ui.appSheet.reason.unavailable"),
        onSelect: service
          ? () => {
              callbacks.onCloseServiceSheet();
              callbacks.onOpenMigration(service);
            }
          : undefined,
      },
      remove: {
        reason: service
          ? removal?.disabledReason
          : tr("ui.appSheet.reason.unavailable"),
        href: removal?.href,
      },
      add: {
        onSelect: () =>
          adoptable && callbacks.onOpenAdoptionDialog(adoptable, false),
      },
      takeOut: {
        onSelect: () =>
          releasable && callbacks.onOpenAdoptionDialog(releasable, true),
      },
    },
  });
}

/**
 * The "…" menu of a board card: the application's one action list, Open
 * aside (the card itself opens), with Details after the power actions.
 */
function buildBoardMenu(
  ctx: PlacementActionContext,
  service: RegistryService,
  members: readonly CanonicalService[],
  removal: ReturnType<typeof removalForService>,
  showDetails: () => void,
): EntityAction[] {
  const { registry, boardMoves, callbacks } = ctx;
  const details = buildRowAction("details", tr("entity.app.details"), Info, {
    onSelect: showDetails,
  });
  if (members.length === 0) {
    return [
      buildRowAction("move", tr("ui.services.moveTo"), ArrowRightLeft, {
        reason: moveUnavailableReason(registry, boardMoves, service),
        onSelect: () => callbacks.onOpenMigration(service),
      }),
      details,
      buildRowAction("remove", tr("ui.services.remove"), Trash2, {
        href: removal.href,
        reason: removal.disabledReason,
        destructive: true,
      }),
    ];
  }
  return [
    details,
    ...buildAppActionsFor(ctx, members, service)
      .filter((action) => action.id !== "open" && action.id !== "logs")
      .map((action) =>
        buildRowAction(
          action.id,
          action.label,
          action.icon as unknown as EntityIcon,
          {
            reason:
              action.state === "disabled" ? action.disabledReason : undefined,
            onSelect: action.onSelect
              ? () => void action.onSelect?.()
              : undefined,
            href: action.href,
            destructive: action.destructive,
          },
        ),
      ),
  ];
}

/** The card's move presentation and its "Start it here again" offer. */
function boardMoveStatusFor(
  service: RegistryService,
  unwindSubmitting: Record<string, boolean>,
  unwindFailures: Record<string, MessageKey>,
  onStartUnwind: (service: RegistryService) => void,
) {
  const shown = moveStatusFor(service);
  if (!shown) return undefined;
  const jobId = service.move_status?.job_id ?? "";
  const failure = unwindFailures[jobId];
  return {
    tone: shown.tone,
    unwind: shown.unwind,
    submitting: Boolean(unwindSubmitting[jobId]),
    failure: failure ? tr(failure) : "",
    onunwind: () => onStartUnwind(service),
  };
}

/** Containers of one server that are not part of the homelab yet. */
function buildUnmanagedCardsOn(
  serverId: string,
  canonicalServices: readonly CanonicalService[],
  runtimeServiceRows: readonly RuntimeServiceRow[],
  callbacks: Pick<
    PlacementActionCallbacks,
    "onOpenServiceSheet" | "onOpenAdoptionDialog"
  >,
): UnmanagedCard[] {
  const ids = new Set(
    unmanagedOn(canonicalServices as CanonicalService[], serverId).map(
      (service) => service.id,
    ),
  );
  return runtimeServiceRows
    .filter((row) => ids.has(row.runtime.id))
    .map((row) => {
      const runtime = row.runtime;
      const stacked = runtime.adoption?.stack_it?.state === "stacked";
      const canStack = runtime.allowed_actions.includes("adopt");
      const stackRefusal = canStack
        ? undefined
        : (adoptionDeniedReason(runtime) ??
          adoptionUnavailableReason(runtime.adoption));
      const showDetails = () => callbacks.onOpenServiceSheet(runtime.id);
      return {
        key: runtime.id,
        runtime,
        name: row.name,
        logoUrl: row.logoSrc,
        openHref: row.accessUrl,
        status: row.status,
        canStack,
        stacked,
        menu: [
          // Offered when the server admits it, listed with its reason when
          // it names one; never offered as a live action it would refuse.
          ...(stacked || (!canStack && !stackRefusal)
            ? []
            : [
                buildRowAction("adopt", tr("ui.services.stackIt"), Layers, {
                  reason: stackRefusal,
                  onSelect: () =>
                    callbacks.onOpenAdoptionDialog(runtime, false),
                }),
              ]),
          buildRowAction("details", tr("entity.app.details"), Info, {
            onSelect: showDetails,
          }),
        ],
        onDetails: showDetails,
      };
    });
}

function buildPlacementCardFor(
  ctx: PlacementActionContext,
  service: RegistryService,
  unwindSubmitting: Record<string, boolean>,
  unwindFailures: Record<string, MessageKey>,
): PlacementCard {
  const {
    registry,
    boardMoves,
    canonicalServices,
    serviceApplications,
    installedUseCases,
    callbacks,
  } = ctx;
  const canMove = canMoveApplication(registry, boardMoves, service);
  const runtime = canonicalServices.find(
    (candidate) => candidate.id === service.id,
  );
  const members =
    serviceApplications.find((candidate) =>
      candidate.components.some((component) => component.id === service.id),
    )?.components ?? (runtime ? [runtime] : []);
  const logo = serviceCardLogo(
    runtime?.catalog,
    service.application_key || runtime?.application_key,
    [
      service.application_key,
      service.application_name,
      service.display_name,
      service.name,
    ],
  );
  const removal = removalForService({
    service,
    canonicalServices,
    serviceApplications,
    installedUseCases,
  });
  const showDetails = () => {
    if (service.id) callbacks.onOpenServiceSheet(service.id);
  };
  return {
    key: service.id || `${service.kit_deployment_id}-${service.name}`,
    service,
    name: applicationLabel(service),
    logoUrl: logo.src,
    openHref: serviceAccessEnabled(registry, boardMoves, service)
      ? applicationEntryUrl(members, serviceOpenUrl({ open_url: service.url }))
      : undefined,
    status: serviceCardStatus(
      registry,
      serviceApplications,
      boardMoves,
      service,
    ),
    statusLabel: boardStatusLabel(service),
    canMove,
    moveTargetKeys: canMove
      ? moveTargetsAmong(registry.servers, service).map(placementServerKey)
      : [],
    ineligibleByServerKey: ineligibleDestinationsByServer(service),
    migrating: isServiceMigrating(registry, boardMoves, service.id),
    migrationMessage: getMigrationMessage(registry, boardMoves, service.id),
    moveStatus: boardMoveStatusFor(
      service,
      unwindSubmitting,
      unwindFailures,
      callbacks.onStartUnwind,
    ),
    menu: buildBoardMenu(ctx, service, members, removal, showDetails),
    onDetails: showDetails,
  };
}

export function buildPlacementColumns(
  ctx: PlacementActionContext,
  extra: {
    canonicalServers: readonly CanonicalServer[];
    canonicalById: ReadonlyMap<string, CanonicalService>;
    runtimeServiceRows: readonly RuntimeServiceRow[];
    activeCockpit: MonitoringCockpitPayload | null;
    unwindSubmitting: Record<string, boolean>;
    unwindFailures: Record<string, MessageKey>;
  },
): PlacementColumn[] {
  const { registry, canonicalServices, callbacks } = ctx;
  const {
    canonicalServers,
    canonicalById,
    runtimeServiceRows,
    activeCockpit,
    unwindSubmitting,
    unwindFailures,
  } = extra;
  return registry.servers.map((server: RegistryServer) => {
    const deployment = registry.kit_deployments.find(
      (candidate) => candidate.id === server.kit_deployment_id,
    );
    const canonical = canonicalServerFor(canonicalServers, server);
    // The server says where it runs; the deployment only answers when the
    // server does not (one deployment can span a home and a cloud server).
    const placed = offeringPlacement(canonical?.offering);
    const cloud = placed
      ? placed === "cloud"
      : Boolean(
          deployment?.server_mode === "cloud" ||
          deployment?.provider_id ||
          deployment?.lease_provider,
        );
    const unmanaged = buildUnmanagedCardsOn(
      server.id,
      canonicalServices,
      runtimeServiceRows,
      callbacks,
    );
    const outside = new Set(unmanaged.map((card) => card.runtime.id));
    return {
      server,
      axes: canonical ? canonicalServerAxes(canonical) : undefined,
      href: serverDetailHref({
        serverId: canonical?.id ?? server.id,
        deploymentId: server.kit_deployment_id,
      }),
      facts: [cloud ? tr("ui.services.cloudVps") : tr("ui.services.localNode")],
      addUseCasesHref: placeUseCasesHref(canonical?.id ?? server.id),
      capacity: serverCapacity(
        cockpitServerFor(activeCockpit?.servers ?? [], server),
      ),
      cards: applicationsOnBoard(
        registry.services.filter((service) => {
          const runtime = canonicalById.get(service.id ?? "");
          return (
            service.server_id === server.id &&
            service.kit_deployment_id === server.kit_deployment_id &&
            !(service.id && outside.has(service.id)) &&
            !(runtime && isHostUnit(runtime))
          );
        }),
      ).map((service) =>
        buildPlacementCardFor(ctx, service, unwindSubmitting, unwindFailures),
      ),
      unmanaged,
    };
  });
}

function placementClassInput(runtime: CanonicalService) {
  return {
    id: runtime.id,
    name: runtime.application_display_name || runtime.name,
    applicationKey: runtime.application_key,
    serviceKey: runtime.service_key,
    catalogId: runtime.catalog?.id,
    targetKind: runtime.target_kind,
    placementClass: runtime.placement_class,
    serverId: runtime.server_id,
    providerId: runtime.placement?.provider_id,
  };
}

export function buildPlacementClassView(params: {
  enabled: boolean;
  serviceApplications: readonly ServiceApplication[];
  canonicalServices: readonly CanonicalService[];
  runtimeServiceRows: readonly RuntimeServiceRow[];
  placementColumns: PlacementColumn[];
}): PlacementClassViewData | null {
  const {
    enabled,
    serviceApplications,
    canonicalServices,
    runtimeServiceRows,
    placementColumns,
  } = params;
  if (!enabled) return null;
  const partition = partitionPlacementBoard({
    applications: serviceApplications.map((application) => ({
      id: application.application_id,
      name: application.display_name,
      applicationKey: application.application_key,
      catalogId: application.catalog?.id,
      serverId: application.server_id,
      system: application.system,
      components: application.components.map(placementClassInput),
    })),
    services: canonicalServices.map(placementClassInput),
  });
  const lifted = new Set(partition.liftedIds);
  const cardFor = (
    item: (typeof partition.native)[number],
    native: boolean,
  ) => {
    const row = item.serviceId
      ? runtimeServiceRows.find((candidate) => candidate.id === item.serviceId)
      : undefined;
    const status = row?.status ?? "unknown";
    return {
      key: `${item.kind}:${item.id}`,
      name: item.name || row?.name || item.id,
      meta: native
        ? tr("ui.placementClasses.native.meta")
        : item.providerId
          ? tr("ui.placementClasses.managed.provider", {
              provider: item.providerId,
            })
          : tr("ui.placementClasses.managed.meta"),
      serviceId: item.serviceId,
      status,
      statusLabel: row?.statusLabel,
      native,
      managedServiceSlots: item.managedServiceSlots,
    };
  };
  return {
    native: partition.native.map((item) => cardFor(item, true)),
    managed: partition.managed.map((item) => cardFor(item, false)),
    columns: columnsWithoutLifted(placementColumns, lifted),
  };
}

/**
 * What the owner can do with the open row: the entries its "…" menu on the
 * board lists, so the sheet and the menu never offer different things.
 */
export function resolveDetailActions(
  detailServiceId: string | null,
  serviceApplications: readonly ServiceApplication[],
  placementColumns: readonly PlacementColumn[],
): EntityAction[] {
  if (!detailServiceId) return [];
  const parts =
    applicationOf(serviceApplications, detailServiceId)?.components ?? [];
  const onCard = new Set([detailServiceId, ...parts.map((part) => part.id)]);
  for (const column of placementColumns) {
    const menu =
      column.cards.find((card) => onCard.has(card.service.id ?? ""))?.menu ??
      column.unmanaged.find((card) => card.runtime.id === detailServiceId)
        ?.menu;
    if (menu) return menu.filter((action) => action.id !== "details");
  }
  return [];
}

/** The one action list of the opened application. */
export function buildDetailAppActions(
  ctx: PlacementActionContext,
  detailMembers: readonly CanonicalService[],
  detailRegistryService: RegistryService | undefined,
  detailActions: readonly EntityAction[],
): AppAction[] {
  if (detailMembers.length > 0) {
    return buildAppActionsFor(ctx, detailMembers, detailRegistryService);
  }
  // A registry row without a live report: the board menu's entries.
  return detailActions.flatMap((entry): AppAction[] =>
    entry.icon
      ? [
          {
            id: entry.id as AppAction["id"],
            label: entry.label,
            icon: entry.icon as unknown as AppAction["icon"],
            state: entry.state === "disabled" ? "disabled" : "ready",
            disabledReason: entry.disabledReason,
            href: entry.href,
            onSelect: entry.onSelect,
            destructive: entry.destructive,
          },
        ]
      : [],
  );
}
