import {
  applicationMoveOutcome,
  moveStatusActive,
  moveStatusDisplay,
  type ApplicationMoveRequest,
  type MoveStatusDisplay,
} from "#lib/api/applicationMove.js";
import type { JobDetail } from "#lib/api/jobs.js";
import type {
  RegistryServer,
  RegistryService,
  ServiceRegistryPayload,
} from "#lib/api/registry.js";
import { tr } from "#lib/i18n.svelte.js";
import { serviceHasActiveMigration } from "#lib/service-card-adapter.js";
import { moveIneligibleLabel } from "#lib/services/move-copy.js";
import {
  moveTargetsFor as moveTargetsAmong,
  serviceAccessEnabled as serviceAccessEnabledFor,
} from "#lib/services/placement.js";
import type { BoardMove } from "./types.js";

/** Move and unwind job ids a registry read reports pending or running. */
export function activeMoveJobs(payload: {
  services: RegistryService[];
}): string[] {
  return payload.services.flatMap((service) => {
    const status = service.move_status;
    if (!status) return [];
    return [
      ...(["pending", "running"].includes(status.job_state)
        ? [status.job_id]
        : []),
      ...(status.unwind_job_id &&
      ["pending", "running"].includes(status.unwind_job_state ?? "")
        ? [status.unwind_job_id]
        : []),
    ];
  });
}

export function moveJobTerminal(job: JobDetail | undefined): boolean {
  return [
    "completed",
    "success",
    "failed",
    "error",
    "canceled",
    "cancelled",
  ].includes(job?.state ?? "");
}

/** The display row of the application's shown move, if it has one. */
export function moveStatusFor(
  service: RegistryService | undefined,
): MoveStatusDisplay | undefined {
  return service?.move_status
    ? moveStatusDisplay(service.move_status)
    : undefined;
}

export function hasPersistedMigration(service?: RegistryService): boolean {
  return serviceHasActiveMigration({
    migration_status: service?.migration_status,
  });
}

export function boardMoveFor(
  boardMoves: Record<string, BoardMove>,
  serviceId: string | undefined,
): BoardMove | undefined {
  if (!serviceId) return undefined;
  return Object.values(boardMoves).find((move) =>
    move.serviceIds.includes(serviceId),
  );
}

export function hasTrackedMigration(
  boardMoves: Record<string, BoardMove>,
  serviceId: string,
): boolean {
  const move = boardMoveFor(boardMoves, serviceId);
  return Boolean(move && !moveJobTerminal(move.job));
}

export function isServiceMigrating(
  registry: ServiceRegistryPayload,
  boardMoves: Record<string, BoardMove>,
  serviceId: string | undefined,
): boolean {
  if (!serviceId) return false;
  const service = registry.services.find((s) => s.id === serviceId);
  const shown = moveStatusFor(service);
  if (shown) return shown.tone === "active";
  return (
    hasTrackedMigration(boardMoves, serviceId) || hasPersistedMigration(service)
  );
}

export function hasActiveMigrations(
  registry: ServiceRegistryPayload,
  boardMoves: Record<string, BoardMove>,
): boolean {
  return (
    Object.values(boardMoves).some((move) => !moveJobTerminal(move.job)) ||
    registry.services.some(
      (service) =>
        hasPersistedMigration(service) ||
        (service.move_status !== undefined &&
          moveStatusActive(service.move_status)),
    )
  );
}

export function serviceAccessEnabled(
  registry: ServiceRegistryPayload,
  boardMoves: Record<string, BoardMove>,
  service: RegistryService,
): boolean {
  return serviceAccessEnabledFor(
    service,
    isServiceMigrating(registry, boardMoves, service.id),
  );
}

/**
 * A new move starts only from an application without a shown move, or one
 * whose move ended moved or aborted.
 */
export function moveStatusAllowsMove(service: RegistryService): boolean {
  const status = service.move_status;
  return (
    !status ||
    (!moveStatusActive(status) &&
      ["aborted", "moved"].includes(status.outcome_state ?? ""))
  );
}

/** The backend offers a move only where the relocation API can make it. */
export function canMoveApplication(
  registry: ServiceRegistryPayload,
  boardMoves: Record<string, BoardMove>,
  service: RegistryService,
): boolean {
  return (
    Boolean(service.move?.destinations.length) &&
    moveStatusAllowsMove(service) &&
    !isServiceMigrating(registry, boardMoves, service.id) &&
    moveTargetsAmong(registry.servers, service).length > 0
  );
}

/** Why "Move to…" is refused for this application, in the owner's words. */
export function moveUnavailableReason(
  registry: ServiceRegistryPayload,
  boardMoves: Record<string, BoardMove>,
  service: RegistryService,
): string | undefined {
  if (canMoveApplication(registry, boardMoves, service)) return undefined;
  if (isServiceMigrating(registry, boardMoves, service.id)) {
    return tr("applicationMove.running");
  }
  if (!moveStatusAllowsMove(service)) return tr("ui.services.moveFinishFirst");
  const refusals = service.move?.ineligible_destinations ?? [];
  if (refusals.length > 0) {
    const codes = new Set(refusals.map((entry) => entry.code));
    return codes.size === 1
      ? moveIneligibleLabel(refusals[0]?.code ?? "")
      : tr("ui.services.moveNoServerFits");
  }
  return registry.servers.length > 1
    ? tr("ui.services.moveUnavailable")
    : tr("ui.services.moveNeedsServer");
}

export function moveTargetLabel(
  registry: ServiceRegistryPayload,
  server: RegistryServer,
): string {
  const stack = registry.kit_deployments.find(
    (deployment) => deployment.id === server.kit_deployment_id,
  );
  return tr("applicationMove.serverOption", {
    server: server.name,
    stack: stack?.name || server.kit_deployment_id,
  });
}

/** A running unwind is labelled as such, not as a move (display row 2). */
export function boardStatusLabel(service: RegistryService): string | undefined {
  return moveStatusFor(service)?.row === 2
    ? tr("applicationMove.status.unwindingBadge")
    : undefined;
}

export function getMigrationMessage(
  registry: ServiceRegistryPayload,
  boardMoves: Record<string, BoardMove>,
  serviceId: string | undefined,
): string {
  if (!serviceId) return "";
  const shown = moveStatusFor(
    registry.services.find((service) => service.id === serviceId),
  );
  if (shown) return tr(shown.key);
  const move = boardMoveFor(boardMoves, serviceId);
  if (move && moveJobTerminal(move.job)) {
    const outcome = applicationMoveOutcome(move.job);
    return tr(`applicationMove.outcome.${outcome?.state ?? "failed"}`);
  }
  if (move?.statusUnavailable) return tr("applicationMove.statusUnavailable");
  if (move || isServiceMigrating(registry, boardMoves, serviceId)) {
    return tr("applicationMove.running");
  }
  return "";
}

export function buildMoveRequestAndScope(
  service: RegistryService,
  destination: NonNullable<RegistryService["move"]>["destinations"][number],
): {
  stackId: string;
  useCase: string;
  request: ApplicationMoveRequest;
  keyScope: string;
  boardKey: string;
} {
  const move = service.move!;
  const stackId = service.kit_deployment_id;
  const useCase = move.use_case?.trim() || "";
  const request: ApplicationMoveRequest = useCase
    ? {
        engine: "native",
        source_agent_id: move.source_agent_id,
        destination_stack_id: destination.kit_deployment_id,
        destination_agent_id: destination.agent_id,
        use_case: useCase,
      }
    : {
        engine: "native",
        source_agent_id: move.source_agent_id,
        destination_stack_id: destination.kit_deployment_id,
        destination_agent_id: destination.agent_id,
        workloads: [move.workload_ref],
      };
  const keyScope = useCase
    ? `move:${stackId}:use_case:${useCase}`
    : `move:${stackId}:workload:${move.workload_ref}`;
  const boardKey = useCase
    ? `${stackId}\nuse_case:${useCase}`
    : `${stackId}\n${move.workload_ref}`;
  return { stackId, useCase, request, keyScope, boardKey };
}

export function matchingMoveServiceIds(
  registry: ServiceRegistryPayload,
  service: RegistryService,
  useCase: string,
): string[] {
  const move = service.move!;
  const stackId = service.kit_deployment_id;
  const memberWorkloadSet = new Set(move.use_case_workloads ?? []);
  return registry.services
    .filter(
      (candidate) =>
        candidate.kit_deployment_id === stackId &&
        candidate.server_id === service.server_id &&
        (useCase
          ? candidate.move?.use_case === useCase ||
            (candidate.move?.workload_ref !== undefined &&
              memberWorkloadSet.has(candidate.move.workload_ref))
          : candidate.move?.workload_ref === move.workload_ref),
    )
    .map((candidate) => candidate.id)
    .filter((id): id is string => Boolean(id));
}

/**
 * Once the server shows a move it is the only source for it: a move started
 * on this page is forgotten when a read shows its job ended (an unwind
 * then shows through move_status alone), or shows a
 * newer move of one of its applications. A move the registry never shows
 * (preflight_failed, a failure before any checkpoint; APPLICATION-MOVE-
 * UNWIND.md section 10) keeps its local outcome until the next move of that
 * application or a reload.
 */
export function filterKeptBoardMoves(
  boardMoves: Record<string, BoardMove>,
  next: ServiceRegistryPayload,
): Record<string, BoardMove> | null {
  const shownBy = new Map(
    next.services.flatMap((service) =>
      service.id && service.move_status
        ? [[service.id, service.move_status] as const]
        : [],
    ),
  );
  const kept = Object.fromEntries(
    Object.entries(boardMoves).filter(([, move]) =>
      move.serviceIds.every((id) => {
        const shown = shownBy.get(id);
        if (!shown) return true;
        return (
          shown.job_id === move.jobId &&
          ["pending", "running"].includes(shown.job_state)
        );
      }),
    ),
  );
  return Object.keys(kept).length !== Object.keys(boardMoves).length
    ? kept
    : null;
}

/**
 * The accepted unwind shows at once, as the registry will report it: its
 * job pending and no further offer. It keeps the board polling, and the
 * next read that succeeds replaces it with the server's state.
 */
export function applyOptimisticUnwind(
  registry: ServiceRegistryPayload,
  jobId: string,
  unwindJobId: string,
): ServiceRegistryPayload {
  return {
    ...registry,
    services: registry.services.map((candidate) =>
      candidate.move_status?.job_id === jobId
        ? {
            ...candidate,
            move_status: {
              ...candidate.move_status,
              unwind_job_id: unwindJobId,
              unwind_job_state: "pending",
              can_unwind: false,
            },
          }
        : candidate,
    ),
  };
}

export function applicationLabel(service: RegistryService | null): string {
  return (
    // "System" is the group of what belongs to no application, not a name.
    (service?.application_key === "system" ? "" : service?.application_name) ||
    service?.display_name ||
    tr("ui.services.application")
  );
}
