import type { RegistryService } from "#lib/api/registry.js";
import type {
  CanonicalService,
  ServiceApplication,
} from "#lib/api/services.js";
import type { CockpitRefreshState } from "#lib/monitoring/cockpit-snapshot.js";
import { addServerHref } from "#lib/server-links.js";
import { containerTerminalTarget } from "#lib/services/application-access.js";
import type { AppAction } from "#lib/services/application-actions.js";
import type { PlacementColumn } from "#lib/services/placement.js";
import type { EntityAction } from "@kombiverselabs/ui/entity";
import type { ServiceCardAction } from "@kombiverselabs/ui/service";
import {
  buildApplicationRows,
  buildRuntimeServiceRows,
  buildSystemServiceGroups,
  filterRuntimeServiceRows,
  groupApplicationRows,
  groupRuntimeServiceRows,
  summarizeApplications,
} from "../inventory-projections.js";
import {
  buildDetailAppActions,
  buildPlacementClassView,
  buildPlacementColumns,
  resolveDetailActions,
  type PlacementActionCallbacks,
  type PlacementActionContext,
} from "../placement-projections.js";
import type {
  RuntimeServiceRow,
  ServicesListGroup,
  ServicesListItem,
} from "../types.js";
import type { ServicesPlacementContext, ServicesStateHost } from "./host.js";

export function activeCockpitValue(
  host: Pick<ServicesStateHost, "cockpitState" | "selectedKitDeploymentId">,
): CockpitRefreshState["snapshot"] {
  return host.cockpitState.snapshot?.kit_deployment_id ===
    host.selectedKitDeploymentId
    ? host.cockpitState.snapshot
    : null;
}

export function runtimeServiceRowsValue(
  host: Pick<
    ServicesStateHost,
    "canonicalServices" | "registry" | "boardMoves"
  > & {
    readonly placementContext: ServicesPlacementContext;
    readonly cardActionsForRuntime: (
      runtime: CanonicalService,
      accessUrl: string | undefined,
    ) => ServiceCardAction[];
  },
): RuntimeServiceRow[] {
  return buildRuntimeServiceRows({
    canonicalServices: host.canonicalServices,
    registry: host.registry,
    boardMoves: host.boardMoves,
    placementContext: host.placementContext,
    cardActionsForRuntime: (runtime, accessUrl) =>
      host.cardActionsForRuntime(runtime, accessUrl),
  });
}

export function canonicalByIdValue(
  host: Pick<ServicesStateHost, "canonicalServices">,
): Map<string, CanonicalService> {
  return new Map(
    host.canonicalServices.map((service) => [service.id, service]),
  );
}

export function detailRowValue(
  host: Pick<ServicesStateHost, "detailServiceId"> & {
    readonly runtimeServiceRows: RuntimeServiceRow[];
  },
): RuntimeServiceRow | undefined {
  return host.detailServiceId
    ? host.runtimeServiceRows.find((row) => row.id === host.detailServiceId)
    : undefined;
}

export function detailApplicationValue(
  host: Pick<ServicesStateHost, "serviceApplications"> & {
    readonly detailRow: RuntimeServiceRow | undefined;
  },
): ServiceApplication | undefined {
  return host.detailRow
    ? host.serviceApplications.find((application) =>
        application.components.some(
          (component) => component.id === host.detailRow?.runtime.id,
        ),
      )
    : undefined;
}

export function detailMembersValue(host: {
  readonly detailApplication: ServiceApplication | undefined;
  readonly detailRow: RuntimeServiceRow | undefined;
}): CanonicalService[] {
  return (
    host.detailApplication?.components ??
    (host.detailRow ? [host.detailRow.runtime] : [])
  );
}

export function detailRegistryServiceValue(
  host: Pick<ServicesStateHost, "detailServiceId" | "registry"> & {
    readonly detailRow: RuntimeServiceRow | undefined;
  },
): RegistryService | undefined {
  return host.detailServiceId
    ? (host.detailRow?.registry ??
        host.registry.services.find(
          (service) => service.id === host.detailServiceId,
        ))
    : undefined;
}

export function detailTerminalValue(host: {
  readonly detailRuntimeService: CanonicalService | undefined;
}) {
  return host.detailRuntimeService
    ? containerTerminalTarget(host.detailRuntimeService)
    : null;
}

export function filteredRuntimeServiceRowsValue(
  host: Pick<ServicesStateHost, "statusFilter"> & {
    readonly runtimeServiceRows: RuntimeServiceRow[];
  },
) {
  return filterRuntimeServiceRows(host.runtimeServiceRows, host.statusFilter);
}

export function runtimeServiceGroupsValue(
  host: Pick<ServicesStateHost, "registry"> & {
    readonly filteredRuntimeServiceRows: RuntimeServiceRow[];
  },
) {
  return groupRuntimeServiceRows(
    host.filteredRuntimeServiceRows,
    host.registry.servers,
  );
}

export function applicationRowsValue(
  host: Pick<
    ServicesStateHost,
    "serviceApplications" | "statusFilter" | "registry"
  > & {
    readonly placementContext: ServicesPlacementContext;
    readonly cardActionsForApplication: (
      application: ServiceApplication,
    ) => ServiceCardAction[];
  },
) {
  return buildApplicationRows({
    serviceApplications: host.serviceApplications,
    statusFilter: host.statusFilter,
    registry: host.registry,
    placementContext: host.placementContext,
    cardActionsForApplication: (application) =>
      host.cardActionsForApplication(application),
  });
}

export function applicationByIdValue(
  host: Pick<ServicesStateHost, "serviceApplications">,
): Map<string, ServiceApplication> {
  return new Map(
    host.serviceApplications.map((application) => [
      application.application_id,
      application,
    ]),
  );
}

export function applicationGroupsValue(
  host: Pick<ServicesStateHost, "registry"> & {
    readonly applicationRows: ServicesListItem[];
  },
) {
  return groupApplicationRows(host.applicationRows, host.registry.servers);
}

export function systemServicesValue(
  host: Pick<ServicesStateHost, "serviceApplications"> & {
    readonly runtimeServiceGroups: ServicesListGroup[];
    readonly canonicalById: Map<string, CanonicalService>;
  },
) {
  return buildSystemServiceGroups(
    host.runtimeServiceGroups,
    host.serviceApplications,
    host.canonicalById,
  );
}

export function applicationSummaryValue(
  host: Pick<ServicesStateHost, "serviceApplications">,
) {
  return summarizeApplications(host.serviceApplications);
}

export function buildActionContext(
  host: ServicesStateHost,
  terminalFactsOn: boolean,
  callbacks: PlacementActionCallbacks,
): PlacementActionContext {
  return {
    registry: host.registry,
    boardMoves: host.boardMoves,
    canonicalServices: host.canonicalServices,
    serviceApplications: host.serviceApplications,
    installedUseCases: host.installedUseCases,
    serverAccessById: host.serverAccessById,
    terminalFactsOn,
    tracker: host.tracker,
    callbacks,
  };
}

export function placementColumnsValue(
  host: Pick<
    ServicesStateHost,
    "canonicalServers" | "unwindSubmitting" | "unwindFailures"
  > & {
    readonly canonicalById: Map<string, CanonicalService>;
    readonly runtimeServiceRows: RuntimeServiceRow[];
    readonly activeCockpit: CockpitRefreshState["snapshot"];
  },
  actionContext: PlacementActionContext,
): PlacementColumn[] {
  return buildPlacementColumns(actionContext, {
    canonicalServers: host.canonicalServers,
    canonicalById: host.canonicalById,
    runtimeServiceRows: host.runtimeServiceRows,
    activeCockpit: host.activeCockpit,
    unwindSubmitting: host.unwindSubmitting,
    unwindFailures: host.unwindFailures,
  });
}

export function boardAddServerHrefValue(
  host: Pick<ServicesStateHost, "registry">,
): string {
  return addServerHref(
    host.registry.kit_deployments.length === 1
      ? host.registry.kit_deployments[0]?.id
      : undefined,
  );
}

export function detailActionsValue(
  host: Pick<ServicesStateHost, "detailServiceId" | "serviceApplications"> & {
    readonly placementColumns: PlacementColumn[];
  },
): EntityAction[] {
  return resolveDetailActions(
    host.detailServiceId,
    host.serviceApplications,
    host.placementColumns,
  );
}

export function detailAppActionsValue(
  host: {
    readonly detailMembers: CanonicalService[];
    readonly detailRegistryService: RegistryService | undefined;
    readonly detailActions: EntityAction[];
  },
  actionContext: PlacementActionContext,
): AppAction[] {
  return buildDetailAppActions(
    actionContext,
    host.detailMembers,
    host.detailRegistryService,
    host.detailActions,
  );
}

export function placementClassViewValue(
  host: Pick<ServicesStateHost, "serviceApplications" | "canonicalServices"> & {
    readonly runtimeServiceRows: RuntimeServiceRow[];
    readonly placementColumns: PlacementColumn[];
  },
  enabled: boolean,
) {
  return buildPlacementClassView({
    enabled,
    serviceApplications: host.serviceApplications,
    canonicalServices: host.canonicalServices,
    runtimeServiceRows: host.runtimeServiceRows,
    placementColumns: host.placementColumns,
  });
}
