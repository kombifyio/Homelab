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
import {
  applicationEntryUrl,
  serverRoleName,
} from "#lib/dashboard/homelab-model.js";
import { stateLabel, tr, trn } from "#lib/i18n.svelte.js";
import {
  serviceCardLogo,
  serviceCardLogoDomain,
  serviceCardLogoSrc,
  serviceCardStatus as resolveServiceCardStatus,
  serviceCardStatusMessage as resolveServiceCardStatusMessage,
  serviceCardUpdate,
  serviceCardUpdateClass,
  faultFromUpdate,
  serviceCardVersion,
  serviceCardVersionNotice,
  serviceIsLocked,
  serviceLockReason,
  serviceOpenUrl,
} from "#lib/service-card-adapter.js";
import {
  applicationLocked,
  applicationOwnership,
  applicationPlacement,
  applicationVersion,
  componentState,
  runtimePlacement,
} from "#lib/services/application-card.js";
import { isHostUnit } from "#lib/services/placement.js";
import type { EntityAction, EntityIcon } from "@kombiverselabs/ui/entity";
import type {
  ServiceCardAction,
  ServicePlacement,
  ServiceStatusKind,
} from "@kombiverselabs/ui/service";
import {
  hasPersistedMigration,
  hasTrackedMigration,
  isServiceMigrating,
  serviceAccessEnabled,
} from "./move-helpers.js";
import {
  ERROR_STATES,
  PENDING_STATES,
  PLACEMENT_KEYS,
  RUNNING_STATES,
  type ApplicationSummary,
  type BoardMove,
  type RuntimeServiceRow,
  type ServicesListGroup,
  type ServicesListItem,
} from "./types.js";

export function registryServiceForRuntime(
  registry: ServiceRegistryPayload,
  runtime: CanonicalService,
): RegistryService | undefined {
  return registry.services.find((service) => service.id === runtime.id);
}

/** The application a row stands for; none for services of no application. */
export function applicationOf(
  serviceApplications: readonly ServiceApplication[],
  serviceId: string | undefined,
): ServiceApplication | undefined {
  return serviceApplications.find(
    (application) =>
      !application.system &&
      application.components.some((component) => component.id === serviceId),
  );
}

export function serviceCardStatus(
  registry: ServiceRegistryPayload,
  serviceApplications: readonly ServiceApplication[],
  boardMoves: Record<string, BoardMove>,
  service: RegistryService,
): ServiceStatusKind {
  // The row speaks for its application: a failing part shows, and an address
  // nobody could measure does not hide what the containers report.
  const application = applicationOf(
    serviceApplications,
    service.id,
  )?.status.toLowerCase();
  return resolveServiceCardStatus({
    ...service,
    status:
      application &&
      (service.status === "unknown" || ERROR_STATES.includes(application))
        ? application
        : service.status,
    operation_state: isServiceMigrating(registry, boardMoves, service.id)
      ? service.migration_status || "queued"
      : undefined,
  });
}

export function buildRuntimeServiceRows(params: {
  canonicalServices: readonly CanonicalService[];
  registry: ServiceRegistryPayload;
  boardMoves: Record<string, BoardMove>;
  placementContext: {
    servers: RegistryServer[];
    kitDeployments: ServiceRegistryPayload["kit_deployments"];
  };
  cardActionsForRuntime: (
    runtime: CanonicalService,
    accessUrl: string | undefined,
  ) => ServiceCardAction[];
}): RuntimeServiceRow[] {
  const {
    canonicalServices,
    registry,
    boardMoves,
    placementContext,
    cardActionsForRuntime,
  } = params;
  return canonicalServices.map((runtime) => {
    const service = registryServiceForRuntime(registry, runtime);
    const server = registry.servers.find(
      (candidate) => candidate.id === runtime.server_id,
    );
    const runtimeState = componentState(runtime);
    const placement = runtimePlacement(runtime, service, placementContext);
    const cardPlacement: ServicePlacement = placement;
    const management = runtime.management_state;
    const migration =
      hasPersistedMigration(service) ||
      hasTrackedMigration(boardMoves, runtime.id);
    const runtimeTargetId =
      runtime.target_kind === "managed_workload"
        ? runtime.placement.managed_target_ref || "managed-workload:unknown"
        : runtime.server_id || "runtime-target:unknown";
    const needsAttention = [
      "error",
      "failed",
      "unhealthy",
      "offline",
      "unknown",
    ].includes(runtimeState.toLowerCase());
    const cardSource = {
      ...service,
      name: runtime.name,
      display_name: service?.display_name || runtime.name,
      type: service?.type || runtime.service_key,
      status: runtimeState,
      health_reason_code: runtime.health.reason_code,
      management_state: runtime.management_state,
      server_id: runtime.server_id,
      server_name: server?.name || service?.server_name,
      placement: cardPlacement,
      operation_state: migration ? "running" : undefined,
    };
    const measured = resolveServiceCardStatus(cardSource);
    const restarting = faultFromUpdate(measured, runtime.version);
    // A component keeps its own recognition: the viewer's logo override
    // belongs to the application, not to each of its parts.
    const runtimeLogoDomain = serviceCardLogoDomain(
      runtime.catalog,
      runtime.application_key,
      runtime.service_key,
      runtime.application_display_name,
      service?.display_name || runtime.name,
    );
    // A running app behind sign-in can have an address without a health
    // measurement. In that case only use the address the runtime exposes.
    const unmeasured =
      service?.status === "unknown" && runtimeState === "running";
    const url =
      (!unmeasured && service?.url) ||
      (typeof runtime.access.url === "string" ? runtime.access.url : undefined);
    // A runtime address must not reopen an app that is moving or stopped.
    const canOpen = service
      ? serviceAccessEnabled(registry, boardMoves, {
          ...service,
          url,
          status: unmeasured ? "running" : service.status,
        })
      : !migration;
    const accessUrl = canOpen
      ? applicationEntryUrl([runtime], serviceOpenUrl({ open_url: url }))
      : undefined;
    return {
      id: runtime.id,
      name: service?.display_name || runtime.name,
      meta:
        management === "observed"
          ? tr("ui.services.discoveredOn", {
              name:
                server?.name ||
                runtime.server_id ||
                tr("ui.services.thisHomelab"),
            })
          : `${service?.type || runtime.service_key || tr("ui.services.serviceFallback")} · ${tr(PLACEMENT_KEYS[placement])}`,
      placement: cardPlacement,
      status: restarting ? "pending" : measured,
      statusLabel: restarting ? undefined : stateLabel(runtimeState),
      statusMessage:
        (restarting
          ? undefined
          : resolveServiceCardStatusMessage(cardSource)) ??
        serviceCardVersionNotice(runtime.version),
      runtimeTargetId,
      targetKind: runtime.target_kind,
      targetLabel:
        runtime.target_kind === "managed_workload"
          ? runtime.placement.provider_id ||
            tr("ui.services.managedProviderTarget")
          : server?.name ||
            runtime.server_id ||
            tr("ui.services.placementUnknown"),
      managementLabel:
        management === "managed"
          ? tr("ui.services.stacked")
          : management === "observed"
            ? tr("ui.services.unstacked")
            : tr("ui.services.ownershipUnknown"),
      workflowLabel: migration
        ? stateLabel(service?.migration_status || "in_progress")
        : undefined,
      freshnessLabel: stateLabel(runtime.placement.freshness.state),
      sourceLabel: runtime.source || undefined,
      details: tr("ui.services.desiredObserved", {
        desired: stateLabel(runtime.desired_state),
        observed: stateLabel(runtime.observed_state),
      }),
      logoDomain: runtimeLogoDomain,
      logoSrc: serviceCardLogoSrc(runtimeLogoDomain, {
        catalog: runtime.catalog,
      }),
      version: serviceCardVersion(runtime.version),
      update: serviceCardUpdate(runtime.version),
      updateClass: serviceCardUpdateClass(runtime.version),
      locked: serviceIsLocked(runtime.mutation_lock),
      lockedReason: serviceLockReason(runtime.mutation_lock),
      attention: needsAttention || migration,
      actions: cardActionsForRuntime(runtime, accessUrl),
      accessUrl,
      desiredState: runtime.desired_state
        ? stateLabel(runtime.desired_state)
        : undefined,
      observedState: runtime.observed_state
        ? stateLabel(runtime.observed_state)
        : undefined,
      runtime,
      registry: service,
      runtimeTargetName:
        server?.name || service?.server_name || runtimeTargetId,
    };
  });
}

export function filterRuntimeServiceRows(
  rows: readonly RuntimeServiceRow[],
  statusFilter: string,
): RuntimeServiceRow[] {
  if (statusFilter === "all") return [...rows];
  if (statusFilter === "observed") {
    return rows.filter(
      (service) => service.runtime.management_state === "observed",
    );
  }
  if (statusFilter === "running") {
    return rows.filter((service) =>
      ["running", "healthy", "reachable"].includes(
        componentState(service.runtime).toLowerCase(),
      ),
    );
  }
  if (statusFilter === "pending") {
    return rows.filter((service) =>
      ["pending", "adopting", "starting"].includes(
        (service.runtime.observed_state || "").toLowerCase(),
      ),
    );
  }
  return rows.filter((service) =>
    ["error", "failed", "unhealthy", "offline"].includes(
      componentState(service.runtime).toLowerCase(),
    ),
  );
}

export function groupRuntimeServiceRows(
  rows: readonly RuntimeServiceRow[],
  servers: readonly RegistryServer[],
): ServicesListGroup[] {
  const groups = new Map<string, ServicesListGroup>();
  for (const service of rows) {
    const existing = groups.get(service.runtimeTargetId);
    if (existing) {
      existing.items.push(service);
      continue;
    }
    const server = servers.find(
      (candidate) => candidate.id === service.runtimeTargetId,
    );
    groups.set(service.runtimeTargetId, {
      id: service.runtimeTargetId,
      name: server?.name || service.runtimeTargetName,
      targetKind: service.targetKind,
      meta: server
        ? `${serverRoleName(server.role)} · ${server.hostname || server.id}`
        : service.targetKind === "managed_workload"
          ? tr("ui.services.managedProviderTarget")
          : tr("ui.services.runtimeTarget"),
      items: [service],
    });
  }
  return Array.from(groups.values())
    .map((group) => ({
      ...group,
      items: group.items.sort(
        (left, right) =>
          Number(Boolean(right.attention)) - Number(Boolean(left.attention)) ||
          left.name.localeCompare(right.name),
      ),
    }))
    .sort((left, right) => left.name.localeCompare(right.name));
}

export function applicationMatchesFilter(
  application: ServiceApplication,
  statusFilter: string,
): boolean {
  const status = application.status.toLowerCase();
  switch (statusFilter) {
    case "all":
      return true;
    case "running":
      return RUNNING_STATES.includes(status);
    case "pending":
      return PENDING_STATES.includes(status);
    case "observed":
      return ["observed", "mixed"].includes(applicationOwnership(application));
    case "error":
      return ERROR_STATES.includes(status);
    default:
      return status === statusFilter;
  }
}

export function buildApplicationRows(params: {
  serviceApplications: readonly ServiceApplication[];
  statusFilter: string;
  registry: ServiceRegistryPayload;
  placementContext: {
    servers: RegistryServer[];
    kitDeployments: ServiceRegistryPayload["kit_deployments"];
  };
  cardActionsForApplication: (
    application: ServiceApplication,
  ) => ServiceCardAction[];
}): ServicesListItem[] {
  const {
    serviceApplications,
    statusFilter,
    registry,
    placementContext,
    cardActionsForApplication,
  } = params;
  return serviceApplications
    .filter((application) => !application.system)
    .filter((application) =>
      applicationMatchesFilter(application, statusFilter),
    )
    .map((application) => {
      const server = registry.servers.find(
        (candidate) => candidate.id === application.server_id,
      );
      const version = applicationVersion(application);
      const ownership = applicationOwnership(application);
      const logo = serviceCardLogo(
        application.catalog ?? application.components[0]?.catalog,
        application.application_key,
        [application.application_key, application.display_name],
      );
      const measured = resolveServiceCardStatus({ status: application.status });
      const restarting = faultFromUpdate(measured, version);
      const status = restarting ? "pending" : measured;
      const actions = cardActionsForApplication(application);
      const stackable = actions.some((action) => action.id === "adopt");
      const lockedComponent = application.components.find((component) =>
        serviceIsLocked(component.mutation_lock),
      );
      return {
        id: application.application_id,
        name: application.display_name,
        meta: [
          trn("ui.services.componentCount", application.components.length),
          server?.name || application.server_id,
          application.catalog?.summary,
        ]
          .filter(Boolean)
          .join(" · "),
        address: application.access.address,
        addressUnavailableReason: application.access.address
          ? undefined
          : application.access.reason
            ? stateLabel(application.access.reason)
            : tr("ui.serviceCards.noAddress"),
        detailsHref: `/services/${encodeURIComponent(application.application_id)}`,
        placement: applicationPlacement(
          application,
          placementContext,
          (runtime) => registryServiceForRuntime(registry, runtime),
        ),
        status,
        statusLabel: restarting ? undefined : stateLabel(application.status),
        // The Stack-it strip carries its own hint, and an error strip must
        // not wear an address note.
        statusMessage:
          application.access.kind === "internal" &&
          !stackable &&
          status !== "error"
            ? tr("ui.services.internalAddressOnlyOpenIt")
            : serviceCardVersionNotice(version),
        // Only the exception is captioned: an app of the homelab needs no label.
        managementLabel:
          ownership === "managed"
            ? undefined
            : ownership === "observed"
              ? tr("ui.services.unstacked")
              : ownership === "mixed"
                ? tr("ui.serviceCards.ownershipMixed")
                : undefined,
        runtimeTargetId: application.server_id,
        targetKind: "server",
        targetLabel: server?.name || application.server_id,
        freshnessLabel:
          application.observed_at || tr("ui.serviceCards.notObserved"),
        logoDomain: logo.domain,
        logoSrc: logo.src,
        version: serviceCardVersion(version),
        update: serviceCardUpdate(version),
        updateClass: serviceCardUpdateClass(version),
        locked: applicationLocked(application),
        lockedReason: serviceLockReason(lockedComponent?.mutation_lock),
        actions,
      } satisfies ServicesListItem;
    });
}

export function groupApplicationRows(
  rows: readonly ServicesListItem[],
  servers: readonly RegistryServer[],
): ServicesListGroup[] {
  const groups = new Map<string, ServicesListGroup>();
  for (const application of rows) {
    const server = servers.find(
      (candidate) => candidate.id === application.runtimeTargetId,
    );
    const group = groups.get(application.runtimeTargetId) || {
      id: application.runtimeTargetId,
      name: server?.name || application.runtimeTargetId,
      meta: server?.hostname || tr("ui.services.nodeBoundApplications"),
      targetKind: "server",
      items: [],
    };
    group.items.push(application);
    groups.set(application.runtimeTargetId, group);
  }
  return Array.from(groups.values());
}

/**
 * Containers of no application, per server. The units of the operating system
 * are no app of the home: they are not listed or counted here, and show only
 * in the technical block of the server's own Services tab.
 */
export function buildSystemServiceGroups(
  runtimeServiceGroups: readonly ServicesListGroup[],
  serviceApplications: readonly ServiceApplication[],
  canonicalById: ReadonlyMap<string, CanonicalService>,
): { containers: ServicesListGroup[] } {
  // A component of a listed application belongs to that application card,
  // never to the system list; only unclassified technical rows land here.
  const applicationComponentIds = new Set(
    serviceApplications
      .filter((application) => !application.system)
      .flatMap((application) =>
        application.components.map((component) => component.id),
      ),
  );
  return {
    containers: runtimeServiceGroups
      .map((group) => ({
        ...group,
        items: group.items.filter((item) => {
          const runtime = canonicalById.get(item.id);
          return (
            runtime !== undefined &&
            !applicationComponentIds.has(item.id) &&
            (runtime.application_key === "system" ||
              runtime.management_state === "observed") &&
            !isHostUnit(runtime)
          );
        }),
      }))
      .filter((group) => group.items.length > 0),
  };
}

export function summarizeApplications(
  serviceApplications: readonly ServiceApplication[],
): ApplicationSummary {
  const applications = serviceApplications.filter((item) => !item.system);
  const statusOf = (item: ServiceApplication) => item.status.toLowerCase();
  return {
    total: applications.length,
    running: applications.filter((item) =>
      RUNNING_STATES.includes(statusOf(item)),
    ).length,
    pending: applications.filter((item) =>
      PENDING_STATES.includes(statusOf(item)),
    ).length,
    observed: applications.filter((item) =>
      ["observed", "mixed"].includes(applicationOwnership(item)),
    ).length,
    error: applications.filter((item) => ERROR_STATES.includes(statusOf(item)))
      .length,
  };
}

export function canonicalServerFor(
  canonicalServers: readonly CanonicalServer[],
  server: RegistryServer,
): CanonicalServer | undefined {
  return (
    canonicalServers.find((canonical) => canonical.id === server.id) ??
    (server.worker_id
      ? canonicalServers.find(
          (canonical) => canonical.worker_id === server.worker_id,
        )
      : undefined)
  );
}

/** "Part of your homelab": yes for a managed row, not yet for a found one. */
export function homelabMembership(state?: string): string {
  if (state === "managed") return tr("ui.serviceSheet.fact.homelabYes");
  if (state === "observed") return tr("ui.serviceSheet.fact.homelabNo");
  return tr("ui.common.unknown");
}

/** One "…" menu entry; a refused one stays listed, disabled, with its reason. */
export function buildRowAction(
  id: string,
  label: string,
  icon: EntityIcon,
  options: {
    onSelect?: () => void;
    href?: string;
    reason?: string;
    destructive?: boolean;
  },
): EntityAction {
  return {
    id,
    icon,
    label: options.reason
      ? tr("ui.services.actionUnavailable", {
          action: label,
          reason: options.reason,
        })
      : label,
    state: options.reason ? "disabled" : "ready",
    disabledReason: options.reason,
    onSelect: options.reason ? undefined : options.onSelect,
    href: options.reason ? undefined : options.href,
    destructive: options.destructive,
  };
}
