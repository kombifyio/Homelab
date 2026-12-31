import { fetchApi } from "../client";
import { apiRequest } from "./helpers";
import type {
  StackKitBackupOperation,
  StackKitLifecycleAcceptedResponse,
  StackKitLifecycleRequest,
} from "./types";

export interface StackKitRecoveryPoint {
  evidenceId: string;
  recordedAt: string;
  currentPlan: boolean;
  state: "recorded" | "clock-skew";
}

function backupRecord(value: unknown): Record<string, unknown> | undefined {
  if (typeof value === "string") {
    try {
      return backupRecord(JSON.parse(value));
    } catch {
      return undefined;
    }
  }
  return value !== null && typeof value === "object" && !Array.isArray(value)
    ? (value as Record<string, unknown>)
    : undefined;
}

/** Node observations are choices, never proof that historical blobs remain. */
export function stackKitBackupResultMatchesScope(
  jobResult: unknown,
  stackId: string,
  agentId: string,
  operation: StackKitBackupOperation,
): boolean {
  const result = backupRecord(jobResult);
  return (
    result?.schema_version === "homelab.stackkit-lifecycle-result/v1" &&
    result.kit_deployment_id === stackId &&
    result.agent_id === agentId &&
    result.operation === operation
  );
}

/** What a finished backup status job of exactly this server says, else undefined. */
export function stackKitBackupStatusData(
  jobResult: unknown,
  agentId: string,
  stackId: string,
): Record<string, unknown> | undefined {
  const result = backupRecord(jobResult);
  if (
    !stackKitBackupResultMatchesScope(
      result,
      stackId,
      agentId,
      "backup_status",
    ) ||
    result?.success !== true
  )
    return undefined;
  const command = backupRecord(result.command_result);
  return command?.schemaVersion === "stackkit.command-result/v1" &&
    command.command === "stackkit backup status" &&
    command.status === "success"
    ? backupRecord(command.data)
    : undefined;
}

export function stackKitRecoveryPoints(
  jobResult: unknown,
  agentId: string,
  stackId: string,
): StackKitRecoveryPoint[] {
  const history = backupRecord(
    stackKitBackupStatusData(jobResult, agentId, stackId)?.history,
  );
  if (!Array.isArray(history?.recoveryPoints)) return [];
  const seen = new Set<string>();
  return history.recoveryPoints.flatMap((value: unknown) => {
    const point = backupRecord(value);
    if (
      typeof point?.evidenceId !== "string" ||
      !/^sha256:[a-f0-9]{64}$/.test(point.evidenceId) ||
      typeof point.recordedAt !== "string" ||
      !Number.isFinite(Date.parse(point.recordedAt)) ||
      typeof point.currentPlan !== "boolean" ||
      (point.state !== "recorded" && point.state !== "clock-skew") ||
      seen.has(point.evidenceId)
    )
      return [];
    seen.add(point.evidenceId);
    return [
      {
        evidenceId: point.evidenceId,
        recordedAt: point.recordedAt,
        currentPlan: point.currentPlan,
        state: point.state,
      },
    ];
  });
}

/**
 * Structured admission denial reason codes for Pro fixed remote-copy storage
 * caps (`internal/backupjobs/admission.go`, D-2026-12-25-02).
 */
export type RemoteCopyCapDenialReason =
  | "remote_copy_cap_exceeded"
  | "remote_copy_usage_unavailable"
  | "remote_copy_cap_unavailable";

export const REMOTE_COPY_CAP_DENIAL_REASONS: ReadonlySet<string> = new Set([
  "remote_copy_cap_exceeded",
  "remote_copy_usage_unavailable",
  "remote_copy_cap_unavailable",
]);

export function isRemoteCopyCapDenialReason(
  value: unknown,
): value is RemoteCopyCapDenialReason {
  return typeof value === "string" && REMOTE_COPY_CAP_DENIAL_REASONS.has(value);
}

function finiteNonNegativeNumber(value: unknown): number | undefined {
  return typeof value === "number" && Number.isFinite(value) && value >= 0
    ? value
    : undefined;
}

function finitePositiveNumber(value: unknown): number | undefined {
  return typeof value === "number" && Number.isFinite(value) && value > 0
    ? value
    : undefined;
}

/**
 * The newest copy of this server's backup in its attached remote store, as
 * the node's backup status last reported it. State "" names an attached
 * store no copy has reached yet. Null when the server has no attached store
 * (its backup stays local) or the evidence does not answer this job.
 */
export interface StackKitOffsiteCopy {
  state: "succeeded" | "failed" | "running" | "paused" | "unverified" | "";
  /** Snapshot time of a finished copy, ISO 8601. */
  time?: string;
  /** Measured off-site storage usage in bytes, when returned. */
  storedBytes?: number;
  /** Fixed plan remote-copy storage cap in bytes (e.g. 200 GB / 500 GB), when returned. */
  maxBytes?: number;
  /** Structured denial reason code when remote copy admission was refused. */
  denialReason?: RemoteCopyCapDenialReason;
}

export function stackKitOffsiteCopy(
  jobResult: unknown,
  agentId: string,
  stackId: string,
): StackKitOffsiteCopy | null {
  const offsite = backupRecord(
    stackKitBackupStatusData(jobResult, agentId, stackId)?.offsite,
  );
  if (!offsite) return null;
  if (
    offsite.state !== "succeeded" &&
    offsite.state !== "failed" &&
    offsite.state !== "running" &&
    offsite.state !== "paused" &&
    offsite.state !== "unverified" &&
    offsite.state !== ""
  )
    return null;
  const copy: StackKitOffsiteCopy = { state: offsite.state };
  if (
    typeof offsite.time === "string" &&
    Number.isFinite(Date.parse(offsite.time))
  )
    copy.time = offsite.time;
  if (copy.state === "succeeded" && !copy.time) return null;
  const storedBytes = finiteNonNegativeNumber(
    backupRecord(offsite.usage)?.stored_bytes ??
      offsite.stored_bytes ??
      offsite.storedBytes,
  );
  if (storedBytes !== undefined) copy.storedBytes = storedBytes;
  const maxBytes = finitePositiveNumber(
    offsite.max_bytes ??
      offsite.maxBytes ??
      offsite.remote_copy_max_bytes ??
      offsite.remoteCopyMaxBytes,
  );
  if (maxBytes !== undefined) copy.maxBytes = maxBytes;
  const rawReason =
    offsite.reason_code ??
    offsite.reasonCode ??
    offsite.denied_reason ??
    offsite.deniedReason;
  if (isRemoteCopyCapDenialReason(rawReason)) copy.denialReason = rawReason;
  return copy;
}

export interface ServerBackupRemoteCopySummary {
  state: string;
  cadence?: string;
  photos_included?: boolean;
  first_copy_at?: string;
  last_copy_at?: string;
  size_bytes?: number;
  max_bytes?: number;
  remote_copy_max_bytes?: number;
  next_copy_at?: string;
  last_failure_at?: string;
  last_failure_reason?: string;
  waiting_for_update?: boolean;
  /** When the copies of an ended plan are deleted. */
  kept_until?: string;
  own_hardware?: boolean;
  recovery_key_missing?: boolean;
  photos?: { state: string; last_copy_at?: string; size_bytes?: number }[];
}

export interface ServerBackupScheduleSummary {
  cadence: string;
  enabled: boolean;
  last_run_at?: string;
  next_run_at?: string;
  remote_copy_denied_at?: string;
  remote_copy_denied_reason?: string;
  remote_copy_max_bytes?: number;
  max_bytes?: number;
}

export interface ServerBackupInventoryServer {
  server_id: string;
  state: string;
  reason_code?: string;
  last_snapshot_at?: string;
  offsite_configured: boolean;
  offsite_stored_bytes?: number;
  offsite_max_bytes?: number;
  remote_copy_max_bytes?: number;
  offsite_measured_at?: string;
  remote_copy?: ServerBackupRemoteCopySummary;
  schedule?: ServerBackupScheduleSummary;
}

export interface RemoteCopyCapSummary {
  storedBytes?: number;
  maxBytes?: number;
  measuredAt?: string;
  denialReason?: RemoteCopyCapDenialReason;
  deniedAt?: string;
}

/**
 * Control-plane backup inventory read for one server (`GET /api/v1/inventory/backups?server_id=`).
 * Carries measured off-site storage usage, optional plan cap bytes, and any
 * remote-copy admission refusal recorded by the backup scheduler.
 */
export async function getServerBackupInventory(
  serverId: string,
  signal?: AbortSignal,
): Promise<ServerBackupInventoryServer | null> {
  const response = await fetchApi<{
    servers?: ServerBackupInventoryServer[];
  }>(`/api/v1/inventory/backups?server_id=${encodeURIComponent(serverId)}`, {
    signal,
  });
  const list = response.data?.servers;
  if (!Array.isArray(list) || list.length === 0) return null;
  return list.find((entry) => entry.server_id === serverId) ?? list[0] ?? null;
}

/**
 * Resolve remote-copy storage cap usage, plan limit, and any cap-related
 * admission denial across control-plane inventory, node backup status, and
 * structured API denial details.
 */
export function extractRemoteCopyCapSummary(
  inventory: ServerBackupInventoryServer | null,
  offsite: StackKitOffsiteCopy | null,
  errorDetails?: unknown,
): RemoteCopyCapSummary {
  const details = backupRecord(errorDetails);
  const storedBytes =
    finiteNonNegativeNumber(details?.stored_bytes ?? details?.storedBytes) ??
    finiteNonNegativeNumber(inventory?.offsite_stored_bytes) ??
    finiteNonNegativeNumber(offsite?.storedBytes);

  const maxBytes =
    finitePositiveNumber(
      details?.max_bytes ?? details?.maxBytes ?? details?.remote_copy_max_bytes,
    ) ??
    finitePositiveNumber(
      inventory?.offsite_max_bytes ??
        inventory?.remote_copy_max_bytes ??
        inventory?.remote_copy?.max_bytes ??
        inventory?.remote_copy?.remote_copy_max_bytes ??
        inventory?.schedule?.remote_copy_max_bytes ??
        inventory?.schedule?.max_bytes,
    ) ??
    finitePositiveNumber(offsite?.maxBytes);

  const detailReason = details?.reason_code ?? details?.reasonCode;
  const scheduleReason = inventory?.schedule?.remote_copy_denied_reason;
  const denialReason: RemoteCopyCapDenialReason | undefined =
    isRemoteCopyCapDenialReason(detailReason)
      ? detailReason
      : isRemoteCopyCapDenialReason(scheduleReason)
        ? scheduleReason
        : offsite?.denialReason;

  const measuredAt =
    typeof inventory?.offsite_measured_at === "string" &&
    Number.isFinite(Date.parse(inventory.offsite_measured_at))
      ? inventory.offsite_measured_at
      : undefined;
  const deniedAt =
    typeof inventory?.schedule?.remote_copy_denied_at === "string" &&
    Number.isFinite(Date.parse(inventory.schedule.remote_copy_denied_at))
      ? inventory.schedule.remote_copy_denied_at
      : undefined;

  return {
    ...(storedBytes !== undefined ? { storedBytes } : {}),
    ...(maxBytes !== undefined ? { maxBytes } : {}),
    ...(measuredAt ? { measuredAt } : {}),
    ...(denialReason ? { denialReason } : {}),
    ...(deniedAt ? { deniedAt } : {}),
  };
}

/**
 * Format off-site backup storage sizes using decimal SI units (1 GB = 10^9 B),
 * matching `internal/backupjobs/admission.go` (200 GB Beta / 500 GB regular).
 */
export function formatRemoteCopyStorageBytes(
  bytes: number,
  formatNum: (value: number, options?: Intl.NumberFormatOptions) => string,
): string {
  if (!Number.isFinite(bytes) || bytes <= 0) {
    return `${formatNum(0)} GB`;
  }
  if (bytes >= 1_000_000_000) {
    const gb = bytes / 1_000_000_000;
    return `${formatNum(gb, { maximumFractionDigits: Number.isInteger(gb) ? 0 : 1 })} GB`;
  }
  if (bytes >= 1_000_000) {
    const mb = bytes / 1_000_000;
    return `${formatNum(mb, { maximumFractionDigits: 1 })} MB`;
  }
  if (bytes >= 1_000) {
    const kb = bytes / 1_000;
    return `${formatNum(kb, { maximumFractionDigits: 0 })} KB`;
  }
  return `${formatNum(bytes)} B`;
}

/** Job completion becomes a staged restore only with matching node evidence. */
function stackKitRestoreWasStaged(
  jobResult: unknown,
  agentId: string,
  anchorId: string,
  stackId: string,
): boolean {
  const result = backupRecord(jobResult);
  const backup = backupRecord(result?.backup);
  return (
    stackKitBackupResultMatchesScope(
      result,
      stackId,
      agentId,
      "backup_restore",
    ) &&
    result?.success === true &&
    backup?.mode === "staged" &&
    backup.snapshot_anchor_id === anchorId &&
    typeof backup.restore_result_id === "string" &&
    /^sha256:[a-f0-9]{64}$/.test(backup.restore_result_id)
  );
}

export interface StackKitStagedRestore {
  restoreResultId: string;
  planHash: string;
  instanceId: string;
  anchorId: string;
  ownerRef: string;
}

export interface StackKitRestoreBinding extends StackKitStagedRestore {
  stackId: string;
  agentId: string;
  nodeId: string;
}

export interface StackKitRestoreAdmission {
  activationOperationId: string;
  restoreResultId: string;
  planHash: string;
}

export interface StackKitRestoreOutcome extends StackKitRestoreAdmission {
  mode: "activated" | "recovered" | "recovery-required";
  verifiedAt?: string;
}

export function stackKitRestoreRequestDigest(
  jobResult: unknown,
  binding: StackKitRestoreBinding,
  actorId: string,
  tenantId: string,
  keySHA256: string,
): string | undefined {
  const receipt = backupRecord(
    backupRecord(jobResult)?.restore_activation_request,
  );
  if (
    receipt?.schema_version !== "homelab.restore-activation-request/v1" ||
    receipt.owner_id !== actorId ||
    (tenantId && receipt.tenant_id !== tenantId) ||
    typeof receipt.tenant_id !== "string" ||
    !receipt.tenant_id ||
    receipt.kit_deployment_id !== binding.stackId ||
    receipt.agent_id !== binding.agentId ||
    receipt.restore_result_id !== binding.restoreResultId ||
    receipt.node_id !== binding.nodeId ||
    receipt.stackkit_instance_id !== binding.instanceId ||
    receipt.owner_approved !== true ||
    receipt.key_sha256 !== keySHA256 ||
    typeof receipt.request_digest !== "string" ||
    !/^[a-f0-9]{64}$/.test(receipt.request_digest)
  )
    return;
  return receipt.request_digest;
}

export function stackKitRestoreNotAdmitted(
  jobResult: unknown,
  binding: StackKitRestoreBinding,
  actorId: string,
  tenantId: string,
  keySHA256: string,
  requestDigest: string,
  jobId: string,
  startedAt: string | undefined,
): boolean {
  const result = backupRecord(jobResult);
  const backup = backupRecord(result?.backup);
  return (
    stackKitRestoreRequestDigest(
      result,
      binding,
      actorId,
      tenantId,
      keySHA256,
    ) === requestDigest &&
    result?.restore_activation_admission === undefined &&
    backup?.mode === "not-admitted" &&
    backup.job_id === jobId &&
    sameRestoreExecutionGeneration(backup.attempt_started_at, startedAt) &&
    backup.restore_result_id === binding.restoreResultId &&
    backup.key_sha256 === keySHA256 &&
    backup.request_digest === requestDigest
  );
}

function sameRestoreExecutionGeneration(
  left: unknown,
  right: unknown,
): boolean {
  const microseconds = (value: unknown): bigint | undefined => {
    if (typeof value !== "string") return;
    const parts = value.match(
      /^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2})(?:\.(\d{1,9}))?(Z|[+-]\d{2}:\d{2})$/,
    );
    if (!parts) return;
    const [, base, , zone] = parts;
    if (base === undefined || zone === undefined) return;
    const seconds = Date.parse(base + zone);
    if (!Number.isFinite(seconds)) return;
    return (
      BigInt(seconds) * 1000n +
      BigInt((parts[2] ?? "").padEnd(6, "0").slice(0, 6))
    );
  };
  const a = microseconds(left),
    b = microseconds(right);
  return a !== undefined && b !== undefined && a === b;
}

const backupDigest = (value: unknown): value is string =>
  typeof value === "string" && /^sha256:[a-f0-9]{64}$/.test(value);

export function stackKitStagedRestore(
  jobResult: unknown,
  agentId: string,
  anchorId: string,
  stackId: string,
): StackKitStagedRestore | undefined {
  if (!stackKitRestoreWasStaged(jobResult, agentId, anchorId, stackId)) return;
  const result = backupRecord(jobResult)!;
  const backup = backupRecord(result.backup)!;
  if (
    !backupDigest(backup.plan_hash) ||
    typeof result.stackkit_instance_id !== "string" ||
    !result.stackkit_instance_id ||
    typeof backup.owner_ref !== "string" ||
    !backup.owner_ref
  )
    return;
  return {
    restoreResultId: backup.restore_result_id as string,
    planHash: backup.plan_hash,
    instanceId: result.stackkit_instance_id,
    anchorId,
    ownerRef: backup.owner_ref,
  };
}

/** Admission is controller-owned job metadata, never caller-supplied custody. */
export function stackKitRestoreAdmission(
  jobResult: unknown,
  binding: StackKitRestoreBinding,
): StackKitRestoreAdmission | undefined {
  const admission = backupRecord(
    backupRecord(jobResult)?.restore_activation_admission,
  );
  if (
    !admission ||
    admission.stack_id !== binding.stackId ||
    admission.agent_id !== binding.agentId ||
    admission.node_id !== binding.nodeId ||
    admission.stackkit_instance_id !== binding.instanceId ||
    admission.restore_result_id !== binding.restoreResultId ||
    admission.plan_hash !== binding.planHash ||
    typeof admission.activation_operation_id !== "string" ||
    !/^restore-[a-z0-9][a-z0-9._-]{0,119}$/.test(
      admission.activation_operation_id,
    )
  )
    return;
  return {
    activationOperationId: admission.activation_operation_id,
    restoreResultId: binding.restoreResultId,
    planHash: binding.planHash,
  };
}

/** A failed job can still carry a verified prior-state recovery receipt. */
export function stackKitRestoreOutcome(
  jobResult: unknown,
  binding: StackKitRestoreBinding,
  operation: StackKitBackupOperation,
  admission: StackKitRestoreAdmission,
): StackKitRestoreOutcome | undefined {
  const result = backupRecord(jobResult);
  if (
    !stackKitBackupResultMatchesScope(
      result,
      binding.stackId,
      binding.agentId,
      operation,
    ) ||
    result?.stackkit_instance_id !== binding.instanceId
  )
    return;
  const backup = backupRecord(result?.backup);
  if (
    backup?.restore_result_id !== binding.restoreResultId ||
    backup.plan_hash !== binding.planHash ||
    backup.activation_operation_id !== admission.activationOperationId
  )
    return;
  if (backup.mode === "recovery-required")
    return { ...admission, mode: "recovery-required" };
  if (backup.mode !== "activated" && backup.mode !== "recovered") return;
  const command = backupRecord(result?.command_result);
  const data = backupRecord(command?.data);
  const verification = backupRecord(data?.verification);
  const signature = backupRecord(data?.signature);
  if (
    command?.schemaVersion !== "stackkit.command-result/v1" ||
    command.status !== "success" ||
    (command.command !== "stackkit backup restore activate" &&
      command.command !== "stackkit backup restore recover") ||
    data?.apiVersion !== "stackkit.restore-activation-result/v1" ||
    data.status !== backup.mode ||
    data.operationId !== admission.activationOperationId ||
    data.restoreResultId !== binding.restoreResultId ||
    data.planHash !== binding.planHash ||
    !backupDigest(data.safetySnapshotId) ||
    !backupDigest(data.managedVolumeSetHash) ||
    verification?.apiVersion !==
      "stackkit.local-backup-restore-verification/v1" ||
    verification.servicesVerified !== true ||
    verification.planHash !== binding.planHash ||
    verification.ownerRef !== binding.ownerRef ||
    !backupDigest(verification.ownerBindingDigest) ||
    typeof verification.pocketIdSubject !== "string" ||
    !verification.pocketIdSubject ||
    signature?.ownerRef !== verification.ownerRef ||
    typeof signature.keyId !== "string" ||
    !signature.keyId ||
    typeof signature.value !== "string" ||
    !signature.value ||
    typeof verification.verifiedAt !== "string" ||
    !Number.isFinite(Date.parse(verification.verifiedAt))
  )
    return;
  return {
    ...admission,
    mode: backup.mode,
    verifiedAt: verification.verifiedAt,
  };
}

export async function runStackKitLifecycleOperation(
  stackId: string,
  request: StackKitLifecycleRequest,
  idempotencyKey?: string,
): Promise<StackKitLifecycleAcceptedResponse> {
  return apiRequest<StackKitLifecycleAcceptedResponse>(
    "POST",
    `/api/v1/stacks/${encodeURIComponent(stackId)}/stackkit/operations`,
    JSON.stringify(request),
    undefined,
    idempotencyKey ? { "Idempotency-Key": idempotencyKey } : undefined,
  );
}
