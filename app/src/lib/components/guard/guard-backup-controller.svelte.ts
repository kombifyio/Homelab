import { tr } from "#lib/i18n.svelte.js";
import type { CanonicalServer } from "#lib/api/registry.js";
import { parseApiError } from "#lib/api/errors.js";
import {
  runStackKitLifecycleOperation,
  getKitDeployment,
  extractRemoteCopyCapSummary,
  stackKitRecoveryPoints,
  stackKitOffsiteCopy,
  stackKitRecoveryReceipts,
  stackKitStagedRestore,
  stackKitRestoreOutcome,
  stackKitBackupResultMatchesScope,
  type StackKitRecoveryPoint,
  type StackKitOffsiteCopy,
  type RecoveryReceipts,
  type StackKitBackupOperation,
  type StackKitRestoreBinding,
  type StackKitRestoreAdmission,
} from "#lib/api/stacks.js";
import { getJob, streamJobProgress } from "#lib/api/jobs.js";
import { authStore } from "#lib/stores/auth.svelte.js";
import {
  readRestoreActivationIntent,
  retainRestoreActivationIntent,
  updateRestoreActivationIntent,
  settleRestoreActivationIntent,
} from "#lib/idempotency/managed-runtime.js";
import { createBackupInventory } from "./guard-backup-inventory.svelte.js";
import {
  activationNotAdmitted,
  checkedRestoreAdmission,
  pendingRestoreActivation,
  type PendingActivation,
} from "./guard-restore-intent.js";

interface BackupOptions {
  getServer: () => CanonicalServer | null;
  getStackId: () => string | undefined;
  getAgentId: () => string | undefined;
  onChanged: () => void | Promise<void>;
}

export function createGuardBackupController(options: BackupOptions) {
  const server = $derived.by(options.getServer);
  const stackId = $derived.by(options.getStackId);
  const agentId = $derived.by(options.getAgentId);

  // The existing node lifecycle owns repository custody and restore. This
  // panel observes its job result and supplies only the selected anchor.
  const backupAvailable = $derived(
    Boolean(
      stackId && agentId && server?.stack_actions?.includes("backup_status"),
    ),
  );
  const restoreAvailable = $derived(
    backupAvailable &&
      server?.stack_actions?.includes("backup_restore") === true,
  );
  const activationAvailable = $derived(
    restoreAvailable &&
      server?.stack_actions?.includes("backup_restore_activate") === true,
  );
  const recoveryAvailable = $derived(
    restoreAvailable &&
      server?.stack_actions?.includes("backup_restore_recover") === true,
  );
  let stagedRestore = $state<StackKitRestoreBinding | null>(null);
  let restoreAdmission = $state<StackKitRestoreAdmission | null>(null);
  let confirmingActivation = $state<"activate" | "recover" | null>(null);
  let restoreVerifiedAt = $state("");
  let historicalRestore = $state(false);
  let trackedBackupOperation = $state<StackKitBackupOperation | null>(null);
  let pendingActivation = $state<PendingActivation | null>(null);
  const restoreBrowserScope = $derived(
    authStore.currentUser?.sub && stackId && server?.id
      ? {
          actorId: authStore.currentUser.sub,
          tenantId:
            authStore.currentUser.tenantId ?? authStore.currentUser.orgId ?? "",
          stackId,
          nodeId: server.id,
        }
      : null,
  );
  let recoveryPoints = $state<StackKitRecoveryPoint[]>([]);
  // This server's newest remote copy, when its backup status reports an
  // attached store. Null on a server without one (its backup stays local).
  let offsiteCopy = $state<StackKitOffsiteCopy | null>(null);
  // What a restore brings back per kind of data; null also for a server whose
  // release does not report it (`statusRead` tells the two apart).
  let receipts = $state<RecoveryReceipts | null>(null);
  let statusRead = $state(false);
  let backupErrorDetails = $state<unknown>(undefined);
  let selectedAnchor = $state("");
  let confirmingRestore = $state(false);
  let backupPhase = $state<
    | "idle"
    | "loading"
    | "loaded"
    | "restoring"
    | "staged"
    | "unverified"
    | "activating"
    | "activated"
    | "recovered"
    | "recovery-required"
  >("idle");
  let backupError = $state<string | null>(null);
  let backupJobId = $state("");
  const selectedPoint = $derived(
    recoveryPoints.find((point) => point.evidenceId === selectedAnchor),
  );
  const backupBusy = $derived(
    backupPhase === "loading" ||
      backupPhase === "restoring" ||
      backupPhase === "activating",
  );
  const backupUnresolved = $derived(backupPhase === "recovery-required");
  let backupBinding = "";
  let backupAttempt = 0;
  let closeBackupJob = () => {};

  $effect(() => {
    const binding = `${server?.id ?? ""}:${stackId ?? ""}:${agentId ?? ""}:${restoreBrowserScope?.actorId ?? ""}:${restoreBrowserScope?.tenantId ?? ""}`;
    if (binding !== backupBinding) {
      backupBinding = binding;
      backupAttempt++;
      closeBackupJob();
      recoveryPoints = [];
      offsiteCopy = null;
      receipts = null;
      statusRead = false;
      backupErrorDetails = undefined;
      selectedAnchor = "";
      confirmingRestore = false;
      backupPhase = "idle";
      backupError = null;
      backupJobId = "";
      stagedRestore = null;
      restoreAdmission = null;
      confirmingActivation = null;
      restoreVerifiedAt = "";
      historicalRestore = false;
      trackedBackupOperation = null;
      pendingActivation = null;
      if (restoreBrowserScope) {
        try {
          const retained = readRestoreActivationIntent(
            window.sessionStorage,
            restoreBrowserScope,
          );
          if (retained) {
            backupPhase = "recovery-required";
            if (retained.binding.agentId !== agentId) {
              backupError = tr("guard.backup.scopeMismatch");
            } else {
              stagedRestore = retained.binding;
              pendingActivation = pendingRestoreActivation(
                retained,
                retained.binding,
              );
              backupJobId = retained.observationJobId ?? retained.jobId ?? "";
              trackedBackupOperation =
                retained.observationOperation ?? "backup_restore_activate";
            }
          }
        } catch {
          backupPhase = "recovery-required";
          backupError = tr("guard.backup.outcomeUnknown");
        }
      }
    }
  });
  const inventory = createBackupInventory(() => server?.id);
  const remoteCopyCap = $derived(
    extractRemoteCopyCapSummary(
      inventory.current,
      offsiteCopy,
      backupErrorDetails,
    ),
  );

  $effect(() => () => {
    backupAttempt++;
    closeBackupJob();
  });

  function followBackupJob(
    id: string,
    operation: StackKitBackupOperation,
    requestedAnchor: string,
    node: string,
    scope: string,
    attempt: number,
    restoreBinding?: StackKitRestoreBinding,
  ) {
    let closed = false;
    let poll: ReturnType<typeof setInterval> | undefined;
    let closeStream = () => {};
    const close = () => {
      closed = true;
      closeStream();
      if (poll) clearInterval(poll);
    };
    const read = async () => {
      if (closed || attempt !== backupAttempt) return;
      try {
        const job = await getJob(id);
        if (closed || attempt !== backupAttempt) return;
        if (job.id !== id || job.kit_deployment_id !== scope) {
          throw new Error(tr("guard.backup.scopeMismatch"));
        }
        if (restoreBinding) {
          const current = await getKitDeployment(scope);
          if (closed || attempt !== backupAttempt) return;
          if (current.id !== scope || !current.stackkit_instance_id)
            throw new Error(tr("guard.backup.scopeMismatch"));
          historicalRestore =
            current.stackkit_instance_id !== restoreBinding.instanceId;
          if (
            operation === "backup_restore_activate" &&
            pendingActivation &&
            activationNotAdmitted(job, restoreBinding, pendingActivation.intent)
          ) {
            pendingActivation = null;
            restoreAdmission = null;
            backupPhase = "staged";
            backupError = tr("guard.backup.notAdmitted");
            close();
            return;
          }
          const admitted = checkedRestoreAdmission(
            job,
            restoreBinding,
            pendingActivation,
            restoreAdmission,
          );
          if (admitted) restoreAdmission = admitted;
          if (
            ["completed", "failed", "canceled", "cancelled"].includes(job.state)
          ) {
            const outcome = restoreAdmission
              ? stackKitRestoreOutcome(
                  job.result,
                  restoreBinding,
                  operation,
                  restoreAdmission,
                )
              : undefined;
            backupPhase = outcome?.mode ?? "recovery-required";
            restoreVerifiedAt = outcome?.verifiedAt ?? "";
            if (
              outcome?.mode === "activated" ||
              outcome?.mode === "recovered"
            ) {
              if (pendingActivation?.intent.requestDigest)
                settleRestoreActivationIntent(
                  window.sessionStorage,
                  pendingActivation.intent,
                );
            }
            backupError =
              outcome && outcome.mode !== "recovery-required"
                ? null
                : tr("guard.backup.outcomeUnknown");
            close();
            await options.onChanged();
          }
          return;
        }
        if (
          job.state === "failed" ||
          job.state === "canceled" ||
          job.state === "cancelled"
        ) {
          backupError = job.error || tr("guard.backup.failed");
          backupErrorDetails = job.result;
          backupPhase = "loaded";
          close();
        } else if (job.state === "completed") {
          if (
            !stackKitBackupResultMatchesScope(
              job.result,
              scope,
              node,
              operation,
            )
          ) {
            throw new Error(tr("guard.backup.scopeMismatch"));
          }
          if (operation === "backup_status") {
            recoveryPoints = stackKitRecoveryPoints(job.result, node, scope);
            offsiteCopy = stackKitOffsiteCopy(job.result, node, scope);
            receipts = stackKitRecoveryReceipts(job.result, node, scope);
            statusRead = true;
            backupErrorDetails = undefined;
            inventory.refresh();
            selectedAnchor = "";
            backupPhase = "loaded";
          } else {
            const staged = stackKitStagedRestore(
              job.result,
              node,
              requestedAnchor,
              scope,
            );
            stagedRestore =
              staged && server?.id
                ? {
                    ...staged,
                    stackId: scope,
                    agentId: node,
                    nodeId: server.id,
                  }
                : null;
            backupPhase = stagedRestore ? "staged" : "unverified";
          }
          close();
          await options.onChanged();
        }
      } catch (cause) {
        if (closed || attempt !== backupAttempt) return;
        const parsed = parseApiError(cause);
        backupError = parsed.message;
        backupErrorDetails = parsed.details;
        if (restoreBinding) {
          backupPhase = "recovery-required";
          close();
          return;
        }
        recoveryPoints = [];
        offsiteCopy = null;
        receipts = null;
        statusRead = false;
        selectedAnchor = "";
        backupPhase = "loaded";
        close();
      }
    };
    closeStream = streamJobProgress(id, {
      onEvent: () => {
        void read();
      },
      onFallback: () => {
        if (!closed && !poll)
          poll = setInterval(() => {
            void read();
          }, 3_000);
      },
    });
    void read();
    return close;
  }

  async function loadRecoveryPoints() {
    if (
      !backupAvailable ||
      !stackId ||
      !agentId ||
      backupBusy ||
      backupUnresolved
    )
      return;
    const node = agentId;
    const scope = stackId;
    const attempt = ++backupAttempt;
    closeBackupJob();
    backupError = null;
    backupErrorDetails = undefined;
    recoveryPoints = [];
    offsiteCopy = null;
    receipts = null;
    statusRead = false;
    selectedAnchor = "";
    confirmingRestore = false;
    backupPhase = "loading";
    historicalRestore = false;
    stagedRestore = null;
    restoreAdmission = null;
    pendingActivation = null;
    confirmingActivation = null;
    restoreVerifiedAt = "";
    try {
      const accepted = await runStackKitLifecycleOperation(scope, {
        operation: "backup_status",
        agent_id: node,
      });
      if (attempt !== backupAttempt) return;
      if (
        !accepted?.job_id ||
        accepted.kit_deployment_id !== scope ||
        accepted.agent_id !== node ||
        accepted.operation !== "backup_status"
      ) {
        throw new Error(tr("guard.backup.scopeMismatch"));
      }
      backupJobId = accepted.job_id;
      trackedBackupOperation = "backup_status";
      closeBackupJob = followBackupJob(
        accepted.job_id,
        "backup_status",
        "",
        node,
        scope,
        attempt,
      );
    } catch (cause) {
      if (attempt !== backupAttempt) return;
      const parsed = parseApiError(cause);
      backupError = parsed.message;
      backupErrorDetails = parsed.details;
      offsiteCopy = null;
      receipts = null;
      statusRead = false;
      backupPhase = "loaded";
    }
  }

  async function stageSelectedRestore() {
    if (
      !restoreAvailable ||
      !stackId ||
      !agentId ||
      !selectedPoint ||
      !confirmingRestore ||
      backupBusy ||
      backupUnresolved
    )
      return;
    const node = agentId;
    const scope = stackId;
    const anchor = selectedPoint.evidenceId;
    const attempt = ++backupAttempt;
    closeBackupJob();
    confirmingRestore = false;
    backupError = null;
    backupPhase = "restoring";
    historicalRestore = false;
    stagedRestore = null;
    restoreAdmission = null;
    pendingActivation = null;
    confirmingActivation = null;
    restoreVerifiedAt = "";
    try {
      const accepted = await runStackKitLifecycleOperation(scope, {
        operation: "backup_restore",
        agent_id: node,
        snapshot_anchor_id: anchor,
        owner_approved: true,
      });
      if (attempt !== backupAttempt) return;
      if (
        !accepted?.job_id ||
        accepted.kit_deployment_id !== scope ||
        accepted.agent_id !== node ||
        accepted.operation !== "backup_restore"
      ) {
        throw new Error(tr("guard.backup.scopeMismatch"));
      }
      backupJobId = accepted.job_id;
      trackedBackupOperation = "backup_restore";
      closeBackupJob = followBackupJob(
        accepted.job_id,
        "backup_restore",
        anchor,
        node,
        scope,
        attempt,
      );
    } catch (cause) {
      if (attempt !== backupAttempt) return;
      backupError = parseApiError(cause).message;
      recoveryPoints = [];
      selectedAnchor = "";
      backupPhase = "loaded";
    }
  }

  async function submitActivationRequest(retry = false) {
    if (
      !stagedRestore ||
      (!retry && !activationAvailable) ||
      !restoreBrowserScope ||
      backupBusy ||
      (!retry &&
        (confirmingActivation !== "activate" || backupPhase !== "staged"))
    )
      return;
    if (retry && !pendingActivation) return;
    const binding = { ...stagedRestore };
    const browserScope = { ...restoreBrowserScope };
    confirmingActivation = null;
    const attempt = ++backupAttempt;
    closeBackupJob();
    backupPhase = "activating";
    backupError = null;
    try {
      if (!retry) {
        const current = await getKitDeployment(binding.stackId);
        if (attempt !== backupAttempt) return;
        if (
          current.id !== binding.stackId ||
          current.stackkit_instance_id !== binding.instanceId
        ) {
          historicalRestore = true;
          backupPhase = "staged";
          return;
        }
        const intent = retainRestoreActivationIntent(
          window.sessionStorage,
          browserScope,
          binding,
        );
        pendingActivation = pendingRestoreActivation(intent, binding);
        restoreAdmission = null;
        backupJobId = "";
      }
      if (!pendingActivation) return;
      const pending = pendingActivation;
      const keyBytes = new Uint8Array(
        await crypto.subtle.digest(
          "SHA-256",
          new TextEncoder().encode(pending.key),
        ),
      );
      if (attempt !== backupAttempt) return;
      pending.intent.keySHA256 = Array.from(keyBytes, (byte) =>
        byte.toString(16).padStart(2, "0"),
      ).join("");
      updateRestoreActivationIntent(window.sessionStorage, pending.intent);
      const accepted = await runStackKitLifecycleOperation(
        pending.binding.stackId,
        pending.request,
        pending.key,
      );
      if (attempt !== backupAttempt) return;
      if (
        !accepted?.job_id ||
        accepted.kit_deployment_id !== pending.binding.stackId ||
        accepted.agent_id !== pending.binding.agentId ||
        accepted.operation !== "backup_restore_activate"
      )
        throw new Error(tr("guard.backup.scopeMismatch"));
      backupJobId = accepted.job_id;
      pending.intent.jobId = accepted.job_id;
      pending.intent.observationJobId = accepted.job_id;
      pending.intent.observationOperation = "backup_restore_activate";
      updateRestoreActivationIntent(window.sessionStorage, pending.intent);
      trackedBackupOperation = "backup_restore_activate";
      closeBackupJob = followBackupJob(
        accepted.job_id,
        "backup_restore_activate",
        pending.binding.anchorId,
        pending.binding.agentId,
        pending.binding.stackId,
        attempt,
        pending.binding,
      );
    } catch (cause) {
      if (attempt !== backupAttempt) return;
      backupPhase = pendingActivation ? "recovery-required" : "staged";
      backupError = pendingActivation
        ? tr("guard.backup.outcomeUnknown")
        : parseApiError(cause).message;
    }
  }

  async function recoverOriginalRestore() {
    if (
      !stagedRestore ||
      !restoreAdmission ||
      !recoveryAvailable ||
      backupBusy ||
      confirmingActivation !== "recover"
    )
      return;
    const binding = { ...stagedRestore };
    const original = { ...restoreAdmission };
    const attempt = ++backupAttempt;
    confirmingActivation = null;
    closeBackupJob();
    backupError = null;
    backupPhase = "activating";
    try {
      const accepted = await runStackKitLifecycleOperation(binding.stackId, {
        operation: "backup_restore_recover",
        agent_id: binding.agentId,
        restore_result_id: original.restoreResultId,
        activation_operation_id: original.activationOperationId,
        restore_plan_hash: original.planHash,
        owner_approved: true,
      });
      if (attempt !== backupAttempt) return;
      if (
        !accepted?.job_id ||
        accepted.kit_deployment_id !== binding.stackId ||
        accepted.agent_id !== binding.agentId ||
        accepted.operation !== "backup_restore_recover"
      )
        throw new Error(tr("guard.backup.scopeMismatch"));
      backupJobId = accepted.job_id;
      if (pendingActivation) {
        pendingActivation.intent.observationJobId = accepted.job_id;
        pendingActivation.intent.observationOperation =
          "backup_restore_recover";
        updateRestoreActivationIntent(
          window.sessionStorage,
          pendingActivation.intent,
        );
      }
      trackedBackupOperation = "backup_restore_recover";
      closeBackupJob = followBackupJob(
        accepted.job_id,
        "backup_restore_recover",
        binding.anchorId,
        binding.agentId,
        binding.stackId,
        attempt,
        binding,
      );
    } catch {
      if (attempt !== backupAttempt) return;
      backupPhase = "recovery-required";
      backupError = tr("guard.backup.outcomeUnknown");
    }
  }

  function observeOriginalRestore() {
    if (!stagedRestore || !backupJobId || !trackedBackupOperation || backupBusy)
      return;
    const binding = { ...stagedRestore };
    const attempt = ++backupAttempt;
    closeBackupJob();
    backupError = null;
    backupPhase = "activating";
    closeBackupJob = followBackupJob(
      backupJobId,
      trackedBackupOperation,
      binding.anchorId,
      binding.agentId,
      binding.stackId,
      attempt,
      binding,
    );
  }

  function resetRestoreSelection() {
    confirmingRestore = false;
    stagedRestore = null;
    restoreAdmission = null;
    pendingActivation = null;
    confirmingActivation = null;
    restoreVerifiedAt = "";
    historicalRestore = false;
    if (backupPhase === "staged" || backupPhase === "unverified")
      backupPhase = "loaded";
  }

  return {
    get available() {
      return backupAvailable;
    },
    get restoreAvailable() {
      return restoreAvailable;
    },
    get activationAvailable() {
      return activationAvailable;
    },
    get recoveryAvailable() {
      return recoveryAvailable;
    },
    get stagedRestore() {
      return stagedRestore;
    },
    get restoreAdmission() {
      return restoreAdmission;
    },
    get restoreVerifiedAt() {
      return restoreVerifiedAt;
    },
    get historicalRestore() {
      return historicalRestore;
    },
    get pendingActivation() {
      return pendingActivation;
    },
    get recoveryPoints() {
      return recoveryPoints;
    },
    get offsiteCopy() {
      return offsiteCopy;
    },
    get receipts() {
      return receipts;
    },
    get statusRead() {
      return statusRead;
    },
    /** The copy the plan includes, as Homelab last knew it. */
    get remoteCopy() {
      return inventory.current?.remote_copy;
    },
    get phase() {
      return backupPhase;
    },
    get error() {
      return backupError;
    },
    get jobId() {
      return backupJobId;
    },
    get remoteCopyCap() {
      return remoteCopyCap;
    },
    get selectedPoint() {
      return selectedPoint;
    },
    get busy() {
      return backupBusy;
    },
    get unresolved() {
      return backupUnresolved;
    },
    get selectedAnchor() {
      return selectedAnchor;
    },
    set selectedAnchor(value: string) {
      selectedAnchor = value;
    },
    get confirmingRestore() {
      return confirmingRestore;
    },
    set confirmingRestore(value: boolean) {
      confirmingRestore = value;
    },
    get confirmingActivation() {
      return confirmingActivation;
    },
    set confirmingActivation(value: "activate" | "recover" | null) {
      confirmingActivation = value;
    },
    loadRecoveryPoints,
    stageSelectedRestore,
    submitActivationRequest,
    recoverOriginalRestore,
    observeOriginalRestore,
    resetRestoreSelection,
  };
}
