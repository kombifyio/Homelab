import {
  applicationMoveRefusalKey,
  applicationUnwindFailureKey,
  startApplicationMove,
  startApplicationUnwind,
} from "#lib/api/applicationMove.js";
import { parseApiError } from "#lib/api/errors.js";
import { getJob } from "#lib/api/jobs.js";
import {
  deleteRegistryService,
  type RegistryServer,
  type RegistryService,
  type ServiceRegistryPayload,
} from "#lib/api/registry.js";
import { confirmInApp } from "#lib/dialogs/in-app-dialog.js";
import { tr, type MessageKey } from "#lib/i18n.svelte.js";
import {
  clearExtendWizardIdempotencyKey,
  mintExtendWizardIdempotencyKey,
} from "#lib/wizard/idempotency-keys.js";
import {
  buildMoveRequestAndScope,
  matchingMoveServiceIds,
  moveJobTerminal,
} from "./move-helpers.js";
import type { BoardMove } from "./types.js";

export type MoveSubmitResult =
  | { ok: true; boardMoves: Record<string, BoardMove> }
  | { ok: false; failure: string; failureKey: MessageKey };

/**
 * The owner's confirmation in the dialog is the approval the relocation API
 * requires. A retry of the same move reuses its Idempotency-Key, so a lost
 * acceptance never starts a second transfer.
 */
export async function submitApplicationMove(params: {
  service: RegistryService;
  destination: NonNullable<RegistryService["move"]>["destinations"][number];
  registry: ServiceRegistryPayload;
  boardMoves: Record<string, BoardMove>;
}): Promise<MoveSubmitResult> {
  const { service, destination, registry, boardMoves } = params;
  const { stackId, useCase, request, keyScope, boardKey } =
    buildMoveRequestAndScope(service, destination);
  const idempotencyKey = mintExtendWizardIdempotencyKey(
    keyScope,
    JSON.stringify(request),
  );
  try {
    const accepted = await startApplicationMove({
      sourceStackId: stackId,
      request,
      idempotencyKey,
    });
    clearExtendWizardIdempotencyKey(keyScope);
    const serviceIds = matchingMoveServiceIds(registry, service, useCase);
    return {
      ok: true,
      boardMoves: {
        ...Object.fromEntries(
          Object.entries(boardMoves).filter(
            ([, other]) =>
              !other.serviceIds.some((id) => serviceIds.includes(id)),
          ),
        ),
        [boardKey]: {
          stackId,
          jobId: accepted.job_id,
          serviceIds,
          statusUnavailable: false,
        },
      },
    };
  } catch (cause) {
    const parsed = parseApiError(cause);
    return {
      ok: false,
      failure: parsed.message,
      failureKey: applicationMoveRefusalKey(parsed.details),
    };
  }
}

export async function executeApplicationUnwind(params: {
  service: RegistryService;
  jobId: string;
  onAccepted: (unwindJobId: string) => void;
}): Promise<MessageKey | null> {
  const { service, jobId, onAccepted } = params;
  try {
    const accepted = await startApplicationUnwind({
      sourceStackId: service.kit_deployment_id,
      jobId,
    });
    onAccepted(accepted.unwind_job_id);
    return null;
  } catch (cause) {
    const parsed = parseApiError(cause);
    return applicationUnwindFailureKey(parsed.status, parsed.details);
  }
}

export async function pollActiveBoardMoves(params: {
  boardMoves: Record<string, BoardMove>;
  isActive: () => boolean;
}): Promise<{ next: Record<string, BoardMove>; finished: boolean } | null> {
  const { boardMoves, isActive } = params;
  // Only the polled keys are written back: a move accepted while this poll
  // awaits is kept as boardMoves holds it then.
  const next: Record<string, BoardMove> = {};
  let finished = false;
  for (const [key, move] of Object.entries(boardMoves)) {
    if (!isActive()) return null;
    if (moveJobTerminal(move.job)) continue;
    try {
      const job = await getJob(move.jobId);
      // The move job belongs to the source StackKit.
      const foreign = Boolean(
        job.kit_deployment_id && job.kit_deployment_id !== move.stackId,
      );
      next[key] = foreign
        ? { ...move, statusUnavailable: true }
        : { ...move, job, statusUnavailable: false };
      finished ||= !foreign && moveJobTerminal(job);
    } catch {
      next[key] = { ...move, statusUnavailable: true };
    }
  }
  if (!isActive()) return null;
  return { next, finished };
}

export function findMoveDestination(
  service: RegistryService | null,
  target: RegistryServer,
) {
  return service?.move?.destinations.find(
    (candidate) =>
      candidate.server_id === target.id &&
      candidate.kit_deployment_id === target.kit_deployment_id,
  );
}

export async function confirmRemoveOldService(): Promise<boolean> {
  return confirmInApp({
    title: tr("ui.services.deleteArchivedService"),
    message: tr("ui.services.thisPermanentlyDeletesTheArchived"),
    confirmText: tr("ui.settings.delete"),
    tone: "danger",
  });
}

export async function deleteArchivedService(
  serviceId: string,
): Promise<{ deleted: true } | { deleted: false; error: string }> {
  try {
    await deleteRegistryService(serviceId);
    return { deleted: true };
  } catch (err) {
    return {
      deleted: false,
      error:
        err instanceof Error
          ? err.message
          : tr("ui.services.failedToDeleteArchivedService"),
    };
  }
}
