import type { JobDetail } from "#lib/api/jobs.js";
import {
  stackKitRestoreAdmission,
  stackKitRestoreRequestDigest,
  stackKitRestoreNotAdmitted,
  type StackKitLifecycleRequest,
  type StackKitRestoreBinding,
  type StackKitRestoreAdmission,
} from "#lib/api/stacks.js";
import {
  updateRestoreActivationIntent,
  settleRestoreActivationIntent,
  type RestoreActivationBrowserIntent,
} from "#lib/idempotency/managed-runtime.js";
import { tr } from "#lib/i18n.svelte.js";

export interface PendingActivation {
  key: string;
  request: StackKitLifecycleRequest;
  binding: StackKitRestoreBinding;
  intent: RestoreActivationBrowserIntent;
}

export function pendingRestoreActivation(
  intent: RestoreActivationBrowserIntent,
  binding: StackKitRestoreBinding,
): PendingActivation {
  return {
    key: intent.key,
    binding,
    intent,
    request: {
      operation: "backup_restore_activate",
      agent_id: binding.agentId,
      restore_result_id: binding.restoreResultId,
      owner_approved: true,
    },
  };
}

export function activationNotAdmitted(
  job: JobDetail,
  restoreBinding: StackKitRestoreBinding,
  intent: RestoreActivationBrowserIntent,
): boolean {
  const digest = stackKitRestoreRequestDigest(
    job.result,
    restoreBinding,
    intent.actorId,
    intent.tenantId,
    intent.keySHA256 ?? "",
  );
  if (!digest || (intent.requestDigest && intent.requestDigest !== digest))
    throw new Error(tr("guard.backup.scopeMismatch"));
  intent.requestDigest = digest;
  updateRestoreActivationIntent(window.sessionStorage, intent);
  if (
    job.state === "failed" &&
    stackKitRestoreNotAdmitted(
      job.result,
      restoreBinding,
      intent.actorId,
      intent.tenantId,
      intent.keySHA256 ?? "",
      digest,
      job.id,
      job.started_at,
    )
  ) {
    settleRestoreActivationIntent(window.sessionStorage, intent);
    return true;
  }
  return false;
}

export function checkedRestoreAdmission(
  job: JobDetail,
  restoreBinding: StackKitRestoreBinding,
  pendingActivation: PendingActivation | null,
  restoreAdmission: StackKitRestoreAdmission | null,
) {
  const admitted = stackKitRestoreAdmission(job.result, restoreBinding);
  if (admitted) {
    if (
      pendingActivation?.intent.jobId &&
      admitted.activationOperationId !==
        `restore-${pendingActivation.intent.jobId}`
    )
      throw new Error(tr("guard.backup.scopeMismatch"));
    if (
      restoreAdmission &&
      restoreAdmission.activationOperationId !== admitted.activationOperationId
    )
      throw new Error(tr("guard.backup.scopeMismatch"));
  }
  return admitted;
}
