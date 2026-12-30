import type { RegistryServer, RegistryService } from "#lib/api/registry.js";
import { moveTargetsFor as moveTargetsAmong } from "#lib/services/placement.js";
import { applyOptimisticUnwind, canMoveApplication } from "../move-helpers.js";
import {
  confirmRemoveOldService,
  deleteArchivedService,
  executeApplicationUnwind,
  findMoveDestination,
  pollActiveBoardMoves,
  submitApplicationMove,
} from "../move-workflows.js";
import type {
  ServicesControllerBookkeeping,
  ServicesMigrationHost,
} from "./host.js";

export function openMigrationAction(
  host: ServicesMigrationHost,
  service: RegistryService,
  target?: RegistryServer,
): void {
  const destination =
    target ?? moveTargetsAmong(host.registry.servers, service)[0];
  if (
    !canMoveApplication(host.registry, host.boardMoves, service) ||
    !destination
  ) {
    return;
  }
  host.moveSource = service;
  host.moveTarget = destination;
  host.moveFailure = null;
  host.actionError = null;
}

export function cancelMigrationAction(host: ServicesMigrationHost): void {
  if (host.moveSubmitting) return;
  host.moveSource = null;
  host.moveTarget = null;
  host.moveFailure = null;
}

export async function pollBoardMoves(
  host: Pick<ServicesMigrationHost, "boardMoves" | "refreshRegistryQuietly">,
  bookkeeping: ServicesControllerBookkeeping,
): Promise<void> {
  const result = await pollActiveBoardMoves({
    boardMoves: host.boardMoves,
    isActive: () => bookkeeping.servicesPageActive,
  });
  if (!result) return;
  // Written back only where the same move is still held: an entry forgotten
  // or replaced while this poll awaited stays so.
  const merged = { ...host.boardMoves };
  let changed = false;
  for (const [key, polled] of Object.entries(result.next)) {
    if (merged[key]?.jobId !== polled.jobId) continue;
    merged[key] = { ...polled, serviceIds: merged[key].serviceIds };
    changed = true;
  }
  if (changed) host.boardMoves = merged;
  if (result.finished) void host.refreshRegistryQuietly();
}

export async function confirmMigrationAction(
  host: ServicesMigrationHost,
  bookkeeping: ServicesControllerBookkeeping,
  target: RegistryServer,
): Promise<void> {
  const service = host.moveSource;
  const destination = findMoveDestination(service, target);
  if (!service || !service.move || !destination || host.moveSubmitting) {
    return;
  }
  host.moveSubmitting = true;
  host.moveFailure = null;
  try {
    const result = await submitApplicationMove({
      service,
      destination,
      registry: host.registry,
      boardMoves: host.boardMoves,
    });
    if (result.ok) {
      host.boardMoves = result.boardMoves;
      host.moveSource = null;
      host.moveTarget = null;
      void pollBoardMoves(host, bookkeeping);
    } else {
      host.moveFailure = result.failure;
      host.moveFailureKey = result.failureKey;
    }
  } finally {
    host.moveSubmitting = false;
  }
}

/**
 * "Start it here again": claims one unwind attempt of the interrupted move.
 * A 409 means the state changed; the registry read that follows shows it.
 */
export async function startUnwindAction(
  host: ServicesMigrationHost,
  bookkeeping: ServicesControllerBookkeeping,
  service: RegistryService,
): Promise<void> {
  const status = service.move_status;
  if (!status?.can_unwind || host.unwindSubmitting[status.job_id]) return;
  host.unwindSubmitting = { ...host.unwindSubmitting, [status.job_id]: true };
  const failure = await executeApplicationUnwind({
    service,
    jobId: status.job_id,
    onAccepted: (unwindJobId) => {
      bookkeeping.registryChanges += 1;
      host.registry = applyOptimisticUnwind(
        host.registry,
        status.job_id,
        unwindJobId,
      );
    },
  });
  await host.refreshRegistryQuietly();
  host.unwindSubmitting = {
    ...host.unwindSubmitting,
    [status.job_id]: false,
  };
  if (failure) {
    host.unwindFailures = {
      ...host.unwindFailures,
      [status.job_id]: failure,
    };
  }
}

export async function handleRemoveOldAction(
  host: ServicesMigrationHost,
  bookkeeping: ServicesControllerBookkeeping,
  serviceId: string,
): Promise<void> {
  if (!(await confirmRemoveOldService())) return;
  try {
    host.saving = true;
    host.actionError = null;
    const outcome = await deleteArchivedService(serviceId);
    if (outcome.deleted) {
      bookkeeping.registryChanges += 1;
      host.registry = {
        ...host.registry,
        services: host.registry.services.filter((s) => s.id !== serviceId),
      };
    } else {
      host.actionError = outcome.error;
    }
  } finally {
    host.saving = false;
  }
}
