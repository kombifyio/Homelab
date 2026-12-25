/**
 * kombify-Homelab API - StackKit deployment compatibility module
 *
 * The backend still exposes the legacy `/stacks` routes. Canonical consumers
 * use StackKit deployment names here; legacy names remain aliases at this one
 * boundary until the route contract can be retired.
 */

import { ApiRequestError, fetchApi, parseApiErrorResponse } from "./client";
import { countedWrite } from "./read-share";
import { fetchWithSessionRenewal } from "#lib/auth/session-renewal.svelte.js";
import { tr } from "#lib/i18n.svelte.js";
import type {
  ManagedProviderID,
  RuntimeOfferingID,
} from "#lib/wizard/types.js";
import { clearCreatingSessionState } from "#lib/logout-cleanup.js";
import {
  normalizeServerOutcome,
  type ServerOutcome,
} from "#lib/support/server-outcome.js";

function looksLikeHtml(body: string): boolean {
  const t = body.trimStart().toLowerCase();
  return t.startsWith("<!doctype") || t.startsWith("<html");
}

function hasDataEnvelope(payload: unknown): payload is { data: unknown } {
  return typeof payload === "object" && payload !== null && "data" in payload;
}

function unwrapApiEnvelope<T>(payload: unknown): T {
  return hasDataEnvelope(payload) ? (payload.data as T) : (payload as T);
}

/**
 * Guard for the raw-`fetch` spec endpoints (yaml import/validate/export) which
 * may be hijacked by a reverse proxy or auth redirect returning an HTML page.
 * Throws a descriptive {@link ApiRequestError} mirroring the original inline
 * checks; otherwise returns so the caller can continue parsing.
 */
function assertNotHtmlResponse(
  response: Response,
  body: string,
  method: string,
): void {
  const contentType = response.headers.get("content-type") || "";
  if (!looksLikeHtml(body) && !contentType.includes("text/html")) {
    return;
  }
  throw new ApiRequestError(
    [502, 503, 504].includes(response.status)
      ? tr("ui.client.runtimeUnreachable")
      : tr("ui.client.unexpectedAnswer"),
    {
      status: response.status,
      url: response.url,
      method,
      contentType,
      responseBodySnippet: body.slice(0, 2000),
    },
  );
}

/**
 * Thin wrapper over {@link fetchApi} that performs the request and returns the
 * unwrapped `data` payload. Most stack endpoints share this exact shape; the
 * helper removes the per-method `const res = await fetchApi(...)` / `return
 * res.data` boilerplate while preserving endpoint, method, body, and the
 * envelope/error semantics of {@link fetchApi}.
 */
async function apiRequest<T>(
  method: string,
  path: string,
  body?: BodyInit,
  timeoutMs?: number,
  headers?: HeadersInit,
): Promise<T> {
  const res = await fetchApi<T>(
    path,
    body === undefined
      ? { method, timeoutMs, headers }
      : { method, body, timeoutMs, headers },
  );
  return res.data;
}

/**
 * Shared implementation for the raw-`fetch` yaml spec endpoints
 * ({@link validateKombinationImport} / {@link importKombinationSpec}). POSTs the
 * raw `content` as `application/yaml`, applies the HTML guard, unwraps the data
 * envelope, and surfaces an `invalid JSON response` error on parse failure.
 * Endpoints, headers, and error messages match the original inline code.
 */
async function postYamlSpec<T>(
  action: string,
  path: string,
  content: string,
): Promise<T> {
  // Through the shared session renewal layer: renew once, replay once.
  const response = await fetchWithSessionRenewal(
    () =>
      countedWrite(() =>
        fetch(path, {
          method: "POST",
          credentials: "include",
          headers: {
            "Content-Type": "application/yaml",
          },
          body: content,
        }),
      ),
    {
      viaGateway: false,
      url: path,
      method: "POST",
      pendingMessage: tr("sessionRenewal.pending"),
    },
  );

  if (!response.ok) {
    throw await parseApiErrorResponse(response, { action, method: "POST" });
  }

  const text = await response.text();
  assertNotHtmlResponse(response, text, "POST");

  try {
    return unwrapApiEnvelope<T>(JSON.parse(text));
  } catch {
    throw new Error(`${action}: invalid JSON response`);
  }
}

// ============================================================================
// StackKit deployment types
// ============================================================================

export interface KitDeployment {
  id: string;
  /** Canonical Homelab identity for this StackKit rollout. */
  kit_deployment_id: string;
  /** Owner-scoped Homelab umbrella containing this rollout. */
  homelab_id?: string;
  /** StackKits catalog identity selected for this rollout. */
  stackkit_id?: string;
  /** StackKits-owned StackSpec/ResolvedPlan stackId, when already bound. */
  stackkit_instance_id?: string;
  name: string;
  provider: string;
  state: string;
  status?: string;
  /** A rollout already brought this homelab up; its first setup is over. */
  home_runs?: boolean;
  services: string[];
  /** Desired application workloads projected from the validated StackSpec v2. */
  desired_workloads?: Array<{ id: string; alternative?: string }>;
  /** Authority used for desired_workloads; absent on legacy deployments. */
  workload_selection_source?: string;
  server_ip?: string;
  runtime_phase?: string;
  server_mode?: string;
  runtime_lane?: string;
  runtime_offering_id?: string;
  provider_id?: string;
  /** Historical non-authoritative provider label. */
  lease_provider?: string;
  ionos_datacenter?: string;
  provider_region?: string;
  simulate_provider_id?: string;
  simulate_node_lifecycle?: string;
  lease_id?: string;
  desired_state?: string;
  billing_mode?: string;
  billing_cadence?: string;
  catalog_ref?: string;
  stackkit_catalog_ref?: string;
  verification_status?: string;
  server_provisioning_mode?: string;
  server_connection_mode?: string;
  server_remote_host_present?: boolean;
  server_remote_user_present?: boolean;
  server_remote_auth_method?: string;
  server_remote_credential_ref?: string;
  server_remote_use_sudo?: boolean;
  server_install_command_required?: boolean;
  /** Row served from the retired legacy store; shown with a "Legacy" label. */
  legacy?: boolean;
  /** Protected public-demo anchor stack; destroy is disabled for it. */
  demo_anchor?: boolean;
  /** A Modern Homelab's connection between home and cloud (S7). */
  federation_link?: KitDeploymentFederationLink;
  created_at: string;
  updated_at: string;
}

/**
 * What the homelab header shows for a Modern Homelab's connection, decided
 * by the server: connected only with a recent verified check and both
 * servers online.
 */
export interface KitDeploymentFederationLink {
  status: "connected" | "checking" | "disconnected" | "needs_person";
  reason_code: string;
  server_id: string;
  server_name: string;
  observed_at: string;
  /** The Cloud server's confirmation at home (S6a2); absent when unknown. */
  member?: KitDeploymentMemberConfirmation;
}

/**
 * How far the person's confirmation of the Cloud server at home got:
 * waiting (with the last attempt's reason), awaiting_approval (with the code
 * the home server's Hub shows), confirming or installed (no person needed),
 * joined.
 */
export interface KitDeploymentMemberConfirmation {
  state: "waiting" | "awaiting_approval" | "confirming" | "installed" | "joined";
  code?: string;
  reason_code?: string;
  /** The server the reason names, when it is known. */
  server_name?: string;
  job_id?: string;
}

export interface StackJobAcceptedResponse {
  success: boolean;
  message: string;
  job_id: string;
}

export type StackKitLifecycleOperation =
  | "plan"
  | "apply"
  | "verify"
  | "upgrade"
  | "drift_detect"
  | "drift_reconcile"
  | "advanced_change_set"
  | "rollback"
  | "restore_drill";

export type StackKitBackupOperation =
  | "backup_run"
  | "backup_configure"
  | "backup_status"
  | "backup_restore"
  | "backup_restore_activate"
  | "backup_restore_recover";

export interface StackKitLifecycleRequest {
  operation: StackKitLifecycleOperation | StackKitBackupOperation;
  agent_id: string;
  target_release?: string;
  /** Canonical proposed StackSpec; validation and execution remain node-owned. */
  candidate_spec?: Record<string, unknown>;
  rollback_target_ref?: string;
  owner_approved?: boolean;
  snapshot_anchor_id?: string;
  restore_result_id?: string;
  activation_operation_id?: string;
  restore_plan_hash?: string;
}

export interface StackKitLifecycleAcceptedResponse {
  job_id: string;
  kit_deployment_id: string;
  agent_id: string;
  operation: StackKitLifecycleOperation | StackKitBackupOperation;
  status: string;
  message?: string;
}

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

export function stackKitRecoveryPoints(
  jobResult: unknown,
  agentId: string,
  stackId: string,
): StackKitRecoveryPoint[] {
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
    return [];
  const command = backupRecord(result.command_result);
  if (
    command?.schemaVersion !== "stackkit.command-result/v1" ||
    command.command !== "stackkit backup status" ||
    command.status !== "success"
  )
    return [];
  const history = backupRecord(backupRecord(command.data)?.history);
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
 * The newest copy of this server's backup in its attached remote store, as
 * the node's backup status last reported it. State "" names an attached
 * store no copy has reached yet. Null when the server has no attached store
 * (its backup stays local) or the evidence does not answer this job.
 */
export interface StackKitOffsiteCopy {
  state: "succeeded" | "failed" | "running" | "";
  /** Snapshot time of a finished copy, ISO 8601. */
  time?: string;
}

export function stackKitOffsiteCopy(
  jobResult: unknown,
  agentId: string,
  stackId: string,
): StackKitOffsiteCopy | null {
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
    return null;
  const command = backupRecord(result.command_result);
  if (
    command?.schemaVersion !== "stackkit.command-result/v1" ||
    command.command !== "stackkit backup status" ||
    command.status !== "success"
  )
    return null;
  const offsite = backupRecord(backupRecord(command.data)?.offsite);
  if (!offsite) return null;
  if (
    offsite.state !== "succeeded" &&
    offsite.state !== "failed" &&
    offsite.state !== "running" &&
    offsite.state !== ""
  )
    return null;
  const copy: StackKitOffsiteCopy = { state: offsite.state };
  if (typeof offsite.time === "string" && Number.isFinite(Date.parse(offsite.time)))
    copy.time = offsite.time;
  if (copy.state === "succeeded" && !copy.time) return null;
  return copy;
}

/** Job completion becomes a staged restore only with matching node evidence. */
export function stackKitRestoreWasStaged(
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

export interface ResumeStackEnrollmentRequest {
  job_id: string;
  lease_id: string;
}

export interface ResumeRemoteEnrollmentRequest {
  pairing_job_id?: string;
  password?: string;
  /** Hosted: rebind the stack to another Wallet server access item. */
  ssh_wallet_item_id?: string;
}

export interface ResumeRemoteEnrollmentResponse {
  success?: boolean;
  message?: string;
  kit_deployment_id?: string;
  pairing_job_id?: string;
  planned_server_id?: string;
  server_remote_host?: string;
  server_remote_user?: string;
  server_remote_port?: number;
  server_remote_auth_method?: string;
  server_remote_credential_ref?: string;
}

export interface StackRolloutContinuationResponse extends StackJobAcceptedResponse {
  kit_deployment_id: string;
  source_job_id: string;
  lease_id: string;
  server_id: string;
  idempotent_replay: boolean;
  provider_vm_create_requested: false;
  bootstrap_token?: string;
  bootstrap_token_expires_at?: string;
  owner_spec_endpoint?: string;
  owner_spec_scopes?: string[];
}

export interface RetryStackRolloutRequest {
  /** The failed deploy job; omitted only for a privileged route settlement. */
  source_job_id?: string;
  /**
   * The managed lease of the failed rollout. A Modern Homelab omits it when
   * neither server was rented; the retry is then bound to the recorded servers.
   */
  lease_id?: string;
  candidate_spec?: Record<string, unknown>;
  owner_approved?: boolean;
}

/** What one privileged route settlement changes for one access policy. */
export interface PrivilegedRouteNotice {
  access_policy_ref: string;
  choice: "local-only" | "keep-remote" | string;
  routes: Array<{ route_ref: string; host?: string }> | null;
  ends_outside_reach: boolean;
  summary: string;
}

export interface PrivilegedRouteOption {
  choice: "local-only" | "keep-remote" | string;
  /** The exact settled StackSpec the owner submits through retry-rollout. */
  candidate_spec: Record<string, unknown>;
  notices: PrivilegedRouteNotice[];
  fresh_second_factor: boolean;
  /** Each setting the candidate corrects. */
  changes: StackSpecFieldChange[] | null;
  /**
   * Whether the installed StackKits release puts this candidate in place of
   * the stored StackSpec; "unverified" when it could not be asked,
   * "not_applied" when Homelab has no applied setup of the server on record,
   * "on_server" when only the server itself can take this choice.
   */
  correction:
    | "ready"
    | "not_supported"
    | "unverified"
    | "not_applied"
    | "on_server"
    | string;
}

/** Without `stored` the setting is new, without `proposed` it is dropped. */
export interface StackSpecFieldChange {
  field: string;
  stored?: unknown;
  proposed?: unknown;
}

/**
 * The owner decision a stack saved before the owner opt-in rule for privileged
 * routes still needs; until it is taken every other change is refused.
 */
export interface PrivilegedRouteDecision {
  access_policy_refs: string[];
  /** Every stored setting the current release does not accept. */
  refused_fields: string[] | null;
  options: PrivilegedRouteOption[];
  /** Set while the server has not applied a choice already sent to it. */
  attempt?: "running" | "failed" | string;
}

export interface RepairStackComponentRequest {
  component: string;
}

export interface RepairStackComponentResponse {
  job_id: string;
}

export interface StackPruneCandidate {
  resource_type: "stack_projection" | "worker_projection";
  id: string;
  name: string;
  class: string;
  reason: string;
}

export interface StackPruneResponse {
  mode: "dry_run" | "apply";
  message: string;
  digest: string;
  candidates: StackPruneCandidate[];
  applied: {
    stacks: number;
    workers: number;
    total: number;
  };
  warnings?: string[];
}

/** The server a provider really provisions for one offering. */
export interface MonthlyRuntimePackage {
  template?: string;
  sku?: string;
  vcpus?: number;
  memory_mb?: number;
  disk_gb?: number;
  region?: string;
}

/** One place managed servers are offered in; the size and its price are the same everywhere. */
export interface ManagedServerLocation {
  id: string;
  /** ISO 3166-1 alpha-2. */
  country_code: string;
  place: string;
  /** Whether the servers here stand inside the European Union. */
  eu: boolean;
  /** The location of an order that names none. */
  default?: boolean;
  /** Provider id to its region here; a provider that is absent does not build here. */
  provider_regions: Record<string, string>;
}

export interface MonthlyRuntimeOffering {
  id: string;
  name: string;
  billing_cadence: string;
  image?: string;
  /** Provider id to the package it provisions; absent where it has none for this offering. */
  provider_packages?: Record<string, MonthlyRuntimePackage>;
  /** Every provider of this offering, default first. */
  provider_order?: string[];
  /** Every place this account can choose, default first. */
  locations?: ManagedServerLocation[];
}

export interface MonthlyRuntimeStatus {
  tenant_id?: string;
  lease_id: string;
  action?: string;
  runtime_offering_id?: string;
  desired_state?: string;
  observed_state?: string;
  lease_state?: string;
  lease_reason?: string;
  enrollment_status?: string;
  ssh_enabled?: boolean;
  status?: {
    id?: string;
    state?: string;
    public_ip?: string;
    ssh_enabled?: boolean;
  } | null;
  ssh?: {
    host?: string;
    port?: number;
    user?: string;
    enabled?: boolean;
  } | null;
  /** Ledger view of the latest start/stop of this resource generation. */
  power?: {
    operation_id: string;
    desired_power_state: "running" | "stopped";
    status: "pending" | "succeeded" | "failed";
    phase: string;
    reason_code?: string;
    retryable?: boolean;
  } | null;
  /** Node-verified outcome of an SSH enable/disable. */
  ssh_access?: {
    enabled: boolean;
    owner_keys_installed: number;
    owner_keys_removed: number;
    owner_keys_present: number;
  } | null;
  /** What a reconnect did to recover the Guard session. */
  reconnect?: {
    agent_restarted: boolean;
    connection_state?: string;
  } | null;
}

export interface MonthlyRuntimeActionOptions {
  force?: boolean;
}

export interface StackMetricValue {
  status: "ok" | "unknown" | "error" | string;
  value?: number;
  unit?: string;
}

export interface StackServerHealth {
  state: "healthy" | "stale" | "offline" | "pending" | "unknown" | string;
  source: string;
  cpu_percent: StackMetricValue;
  memory_percent: StackMetricValue;
  disk_percent: StackMetricValue;
  uptime_seconds: StackMetricValue;
  updated_at?: string;
  notes?: string[];
}

export interface StackServerAddress {
  address: string;
  scope: string;
  provenance: string;
}

export interface StackServerEndpoint {
  service_id?: string;
  service_key?: string;
  name?: string;
  url: string;
  domain?: string;
  visibility?: string;
  health?: string;
  provenance?: string;
  source: string;
  observed_at?: string;
}

export interface StackServerStackKit {
  name?: string;
  catalog_ref?: string;
  version?: string;
  mode?: string;
  context?: string;
  paas?: string;
  compute_tier?: string;
  state: string;
  sources: string[];
}

export interface StackOperationServer {
  id: string;
  /** Canonical server id when `id` is the agent's worker id. */
  server_id?: string;
  hostname: string;
  role: string;
  status: string;
  assignment: "stack" | "unassigned" | string;
  kit_deployment_id?: string;
  agent_id: string;
  ip?: string;
  host_addresses?: StackServerAddress[];
  os?: string;
  os_version?: string;
  arch?: string;
  domains?: string[];
  service_endpoints?: StackServerEndpoint[];
  stackkit?: StackServerStackKit;
  last_seen?: string;
  approved: boolean;
  approved_at?: string;
  precheck_state: string;
  source?: "worker-registry" | "managed-runtime" | string;
  lease_id?: string;
  runtime_lane?: string;
  runtime_offering_id?: string;
  desired_state?: string;
  enrollment_status?: string;
  assignable?: boolean;
  last_outcome?: ServerOutcome;
  capabilities: {
    cpu_cores?: number;
    ram_mb?: number;
    disk_gb?: number;
    gpu?: string;
    has_nvme?: boolean;
    has_hw_transcode?: boolean;
    docker_version?: string;
    // Agent identity and the two provenance halves of the service model. They
    // are what lets the dashboard explain an empty service list instead of
    // only reporting it.
    agent_version?: string;
    stackkit_manifest_observed?: boolean;
    service_discovery_observed?: boolean;
    provider?: string;
    lifecycle_state?: string;
    connection_state?: string;
    health_state?: string;
    runtime_slot_key?: string;
    runtime_slot_id?: string;
    runtime_slot_generation?: string;
    stackkit?: string;
    tags?: string;
    tenant_id?: string;
    runtime_lane?: string;
    runtime_offering_id?: string;
    lease_id?: string;
    desired_state?: string;
    enrollment_status?: string;
    runtime_ssh_host?: string;
    runtime_ssh_user?: string;
    runtime_ssh_port?: number;
    region?: string;
    image?: string;
    // These fields are emitted by the backend authority-aware inventory.
    // They are the only basis for exposing stale-custody resolution in the
    // server Settings view.
    execution_authority?: string;
    authority_state?: string;
  };
  health: StackServerHealth;
}

export type StackOperationServerWire = Omit<
  StackOperationServer,
  "last_outcome"
> & {
  last_outcome?: unknown;
};

export function normalizeStackOperationServer(
  server: StackOperationServerWire,
): StackOperationServer {
  return {
    ...server,
    last_outcome: normalizeServerOutcome(server.last_outcome) ?? undefined,
  };
}

type StackOperationsPayloadWire = Omit<
  StackOperationsPayload,
  "stack" | "servers" | "retiredServers"
> & {
  stack: KitDeployment;
  servers: StackOperationServerWire[];
  retiredServers?: StackOperationServerWire[];
};

type StackServerDetailsPayloadWire = Omit<
  StackServerDetailsPayload,
  "stack" | "server"
> & {
  stack: KitDeployment;
  server: StackOperationServerWire;
};

export interface StackOperationService {
  id?: string;
  name: string;
  display_name: string;
  type: string;
  status: string;
  url?: string;
  port?: number;
  target_server?: string;
  target_server_id?: string;
  desired_state?: string;
  observed_state?: string;
  access?: {
    mode: "direct" | "relay" | "unavailable" | string;
    url?: string;
    access_profile_ref?: string;
    reason_code?: string;
    route_id?: string;
  };
  allowed_actions?: Array<"start" | "stop" | "restart" | string>;
}

export interface StackReadiness {
  status: string;
  can_start: boolean;
  required_servers: number;
  approved_servers: number;
  connected_servers: number;
  pending_servers: number;
  assigned_servers: number;
  available_servers: number;
  unassigned_servers: number;
  message: string;
  review_required: boolean;
}

export interface StackNextStep {
  id: string;
  label: string;
  description: string;
  status: "completed" | "current" | "pending" | string;
  action?: string;
}

export interface StackOperationKPIs {
  registered_servers: number;
  healthy_servers: number;
  running_services: number;
  active_alerts: number;
}

export interface StackOperationMonitoring {
  status: string;
  queryBackend: string;
  queryBackendStatus?: string;
  ingestBackend: string;
  ingestStatus?: string;
  otlpStatus?: string;
  collectorMode: string;
  compatibilityMode: string;
  seriesCount?: number;
  unscopedAlerts?: number;
  alertRuleCount?: number;
  queryProof?: string;
  rangeProof?: string;
  message?: string;
}

export interface StackOperationAlert {
  name: string;
  severity: string;
  message: string;
  value: number;
  status: string;
  labels?: Record<string, string>;
}

export interface StackLatestFailure {
  job_id: string;
  type: string;
  state: string;
  step?: string;
  message?: string;
  error?: string;
  reason?: string;
  /** The one server the failed job ran on. */
  server_id?: string;
  signature_id?: string;
  playbook_ref?: string;
  /** The agent on that server the job dispatched to. */
  agent_id?: string;
  lease_id?: string;
  runtime_ip?: string;
  runtime_phase?: string;
  target_bootstrap?: Record<string, unknown>;
  runtime_diagnostics?: Record<string, unknown>;
  diagnostics_available: boolean;
  created_at?: string;
  updated_at?: string;
}

export interface StackRuntimeLifecyclePhase {
  id: string;
  status: "pending" | "running" | "completed" | "failed" | string;
  message?: string;
  observed_at?: string;
  evidence?: Record<string, unknown>;
}

export interface StackRuntimeLifecycle {
  version: "homelab.runtime-lifecycle/v1" | string;
  current_phase?: string;
  last_safe_checkpoint?: string;
  phases: StackRuntimeLifecyclePhase[];
}

export interface StackOperationsJob {
  id: string;
  type: string;
  state: string;
  progress: number;
  step?: string;
  message?: string;
  error?: string;
  wait_reason?: string;
  next_resume_at?: string;
  resume_available_at?: string;
  resume_available?: boolean;
  /** The one server the job runs on. */
  server_id?: string;
  /** The agent on that server the job dispatches to. */
  agent_id?: string;
  /** Fallback target for rows recorded before `server_id`. */
  lease_id?: string;
  runtime_ip?: string;
  created_at?: string;
  updated_at?: string;
}

export interface StackOperationsPayload {
  stack: KitDeployment & { status?: string; state?: string };
  readiness: StackReadiness;
  nextSteps: StackNextStep[];
  kpis: StackOperationKPIs;
  servers: StackOperationServer[];
  /** Terminal managed generations excluded from current inventory and KPIs. */
  retiredServers?: StackOperationServer[];
  services: StackOperationService[];
  monitoring: StackOperationMonitoring;
  alerts: StackOperationAlert[];
  currentJob?: StackOperationsJob | null;
  runtimeLifecycle?: StackRuntimeLifecycle | null;
  latestFailure?: StackLatestFailure | null;
  custodyLeases?: StackCustodyLease[] | null;
}

/**
 * A managed-runtime lease that still holds custody but has no machine behind
 * it. It is deliberately not a server: rendering it as one produced cards for
 * VMs that had already been deleted at the provider.
 */
export interface StackCustodyLease {
  lease_id: string;
  server_id?: string;
  label: string;
  provider?: string;
  reason: string;
  status?: string;
  last_known_ip?: string;
  updated_at?: string;
  allowed_actions?: Array<"decommission" | "resolve_custody">;
}

export interface StackServerDetailsPayload {
  stack: KitDeployment & { status?: string; state?: string };
  server: StackOperationServer;
  services: StackOperationService[];
  checks: StackServerCheck[];
  logs: Array<Record<string, unknown>>;
  health: StackServerHealth;
  monitoring: StackOperationMonitoring;
  privileged_route_decision?: PrivilegedRouteDecision;
  /** The stored StackSpec v2 a change set starts from. */
  stack_spec?: Record<string, unknown>;
}

export interface StackServerCheck {
  id: string;
  worker_id: string;
  kit_deployment_id?: string;
  check_type: string;
  description?: string;
  blocking: boolean;
  status: string;
  message?: string;
  details?: Record<string, unknown>;
  error?: string;
  executed_at?: string;
  duration_ms?: number;
  request_id?: string;
}

// ============================================================================
// Import/Export Types
// ============================================================================

/**
 * Validation error from import validation
 */
export interface ImportValidationError {
  path: string;
  code: string;
  message: string;
}

/**
 * Result of import validation
 * NOTE: StackKit detection happens AFTER import in the Unifier process,
 * not during validation preview.
 */
export interface ImportValidationResult {
  valid: boolean;
  errors?: ImportValidationError[];
  warnings?: ImportValidationError[];
}

/**
 * Result of a successful import
 */
export interface ImportResult {
  kit_deployment_id: string;
  job_id: string;
  name: string;
  state: string;
  message: string;
  source: string;
  redirect?: string;
}

export interface AssignStackWorkerResponse {
  kit_deployment_id: string;
  worker_id: string;
  server: StackOperationServer;
}

type AssignStackWorkerResponseWire = Omit<
  AssignStackWorkerResponse,
  "server"
> & { server: StackOperationServerWire };

export interface AddManagedRuntimeServerRequest {
  /** Stable logical server slot. Reusing it resumes the same intent. */
  runtime_slot_key?: string;
  node_role?: "foundation" | "worker" | "storage" | string;
  runtime_offering_id?: string;
  provider_id: ManagedProviderID;
  ionos_datacenter?: string;
  provider_region?: string;
  stackkit?: string;
  services?: string[];
}

export interface AddManagedRuntimeServerResponse {
  kit_deployment_id: string;
  job_id?: string;
  runtime_slot_key: string;
  runtime_slot_id: string;
  lease_id: string;
  runtime_server_id: string;
  resource_generation_id: string;
  operation_id: string;
  provider_id: ManagedProviderID;
  ionos_datacenter?: string;
  provider_region?: string;
  node_role: string;
  runtime_offering_id: string;
  enrollment_status: string;
  runtime_phase: "lease_pending";
  idempotent_replay: boolean;
  message: string;
  warnings?: string[];
}

export interface MonthlyRuntimeCleanupReadback {
  lease_id: string;
  lease: {
    desired_terminal: boolean;
    observed_terminal: boolean;
  };
  server: {
    bound: boolean;
    terminal: boolean;
  };
  provider_operation: {
    found: boolean;
    terminal: boolean;
    absence_evidence_ref?: string;
    capacity_released: boolean;
  };
}

/**
 * Result of export
 */
export interface ExportResult {
  content: string;
  format: "yaml" | "json";
  kit_deployment_id: string;
  exported_at: string;
}

// ============================================================================
// Legacy `/stacks` route compatibility functions
// ============================================================================

export async function listKitDeployments(): Promise<KitDeployment[]> {
  return apiRequest<KitDeployment[]>("GET", "/api/v1/stacks");
}

export async function getKitDeployment(
  kitDeploymentId: string,
): Promise<KitDeployment> {
  return apiRequest<KitDeployment>(
    "GET",
    `/api/v1/stacks/${encodeURIComponent(kitDeploymentId)}`,
  );
}

async function requestOrphanCleanup(
  mode: "dry_run" | "apply",
  digest?: string,
  stackId?: string,
): Promise<StackPruneResponse> {
  const res = await fetchApi<StackPruneResponse>(
    "/api/v1/stacks/prune-orphans",
    {
      method: "POST",
      body: JSON.stringify({ mode, digest, stack_id: stackId }),
      timeoutMs: 30_000,
    },
  );
  clearCreatingSessionState();
  return res.data;
}

// Cleanup is a reviewed two-phase projection operation. Neither phase calls a
// provider lifecycle; apply is accepted only for the exact current plan.
export function planOrphanCleanup(
  stackId?: string,
): Promise<StackPruneResponse> {
  return requestOrphanCleanup("dry_run", undefined, stackId);
}

export function applyOrphanCleanup(
  digest: string,
  stackId?: string,
): Promise<StackPruneResponse> {
  return requestOrphanCleanup("apply", digest, stackId);
}

/**
 * Starts the confirmation of a Modern Homelab's Cloud server at home: the
 * person then approves it with a passkey in the home server's Hub. Every start
 * is a new job; the code stays the same while the request is open.
 */
export async function confirmCloudServerAtHome(
  kitDeploymentId: string,
): Promise<StackJobAcceptedResponse> {
  return apiRequest<StackJobAcceptedResponse>(
    "POST",
    `/api/v1/homelab/kit-deployments/${encodeURIComponent(kitDeploymentId)}/identity-join`,
    JSON.stringify({ owner_approved: true }),
    undefined,
    { "Idempotency-Key": crypto.randomUUID() },
  );
}

export interface DeployStackSettlementRequest {
  candidate_spec: Record<string, unknown>;
  owner_approved: boolean;
}

export async function deployStack(
  stackId: string,
  idempotencyKey?: string,
  settlement?: DeployStackSettlementRequest,
): Promise<StackJobAcceptedResponse> {
  const encoded = encodeURIComponent(stackId);
  return apiRequest<StackJobAcceptedResponse>(
    "POST",
    `/api/v1/stacks/${encoded}/deploy`,
    settlement ? JSON.stringify(settlement) : undefined,
    undefined,
    idempotencyKey ? { "Idempotency-Key": idempotencyKey } : undefined,
  );
}

export async function provisionStack(
  stackId: string,
  idempotencyKey?: string,
): Promise<StackJobAcceptedResponse> {
  const encoded = encodeURIComponent(stackId);
  return apiRequest<StackJobAcceptedResponse>(
    "POST",
    `/api/v1/stacks/${encoded}/provision`,
    undefined,
    undefined,
    idempotencyKey ? { "Idempotency-Key": idempotencyKey } : undefined,
  );
}

export async function resumeStackEnrollment(
  stackId: string,
  req: ResumeStackEnrollmentRequest,
): Promise<StackRolloutContinuationResponse> {
  const encoded = encodeURIComponent(stackId);
  return apiRequest<StackRolloutContinuationResponse>(
    "POST",
    `/api/v1/stacks/${encoded}/resume-enrollment`,
    JSON.stringify(req),
  );
}

export async function resumeRemoteEnrollment(
  stackId: string,
  req: ResumeRemoteEnrollmentRequest = {},
): Promise<ResumeRemoteEnrollmentResponse> {
  const encoded = encodeURIComponent(stackId);
  return apiRequest<ResumeRemoteEnrollmentResponse>(
    "POST",
    `/api/v1/stacks/${encoded}/resume-remote-enrollment`,
    JSON.stringify(req),
  );
}

export async function retryStackRollout(
  stackId: string,
  req: RetryStackRolloutRequest,
): Promise<StackRolloutContinuationResponse> {
  const encoded = encodeURIComponent(stackId);
  return apiRequest<StackRolloutContinuationResponse>(
    "POST",
    `/api/v1/stacks/${encoded}/retry-rollout`,
    JSON.stringify(req),
  );
}

// repairStackComponent repairs one degraded component of a completed rollout
// on the existing server; denials use the structured outcome envelope.
export async function repairStackComponent(
  stackId: string,
  req: RepairStackComponentRequest,
): Promise<RepairStackComponentResponse> {
  const encoded = encodeURIComponent(stackId);
  return apiRequest<RepairStackComponentResponse>(
    "POST",
    `/api/v1/stacks/${encoded}/repair`,
    JSON.stringify(req),
  );
}

/** What a deletion does to the homelab's servers. */
export type ServerDisposition = "kept" | "deleted";

export interface DestroyStackOptions {
  /** Every offline server of the stack, by id, after the API asked for it. */
  confirmServerIds?: string[];
  /** Also give up the kombify.me address a detached homelab would keep. */
  releaseAddress?: boolean;
  /**
   * What the dialog told the owner happens to the servers. The backend refuses
   * with `server_disposition_changed` when it handles them the other way.
   */
  serverDisposition?: ServerDisposition;
}

// destroyStack tears down the stack's runtime resources and removes the entry
// from the dashboard. The backend rejects it for the protected demo anchor.
// When a server of the stack was deleted, the first request is refused with
// `server_absence_confirmation_required` (see offlineServersFromDestroyError);
// the owner's confirmation of those servers goes in `confirmServerIds`.
export async function destroyStack(
  stackId: string,
  options?: DestroyStackOptions,
): Promise<StackJobAcceptedResponse> {
  const encoded = encodeURIComponent(stackId);
  const confirm = options?.confirmServerIds ?? [];
  const body: Record<string, unknown> = {};
  if (confirm.length > 0)
    body.offline_removal = {
      confirm_server_ids: confirm,
      ...(options?.releaseAddress ? { release_address: true } : {}),
    };
  if (options?.serverDisposition)
    body.server_disposition = options.serverDisposition;
  return apiRequest<StackJobAcceptedResponse>(
    "POST",
    `/api/v1/stacks/${encoded}/destroy`,
    Object.keys(body).length > 0 ? JSON.stringify(body) : undefined,
    // A Modern Homelab ends the link on both servers before it answers.
    120_000,
  );
}

// serverDispositionFromDestroyError returns what the deletion really does to
// the servers when the backend refused a destroy because the dialog said the
// opposite (`server_disposition_changed`); null for any other error.
export function serverDispositionFromDestroyError(
  details: unknown,
): ServerDisposition | null {
  if (typeof details !== "object" || details === null) return null;
  const { reason_code: reason, server_disposition: disposition } = details as {
    reason_code?: unknown;
    server_disposition?: unknown;
  };
  if (reason !== "server_disposition_changed") return null;
  return disposition === "kept" || disposition === "deleted"
    ? disposition
    : null;
}

export interface OfflineStackServer {
  id: string;
  name: string;
  /** The owner detached it; what runs on it goes on. */
  disconnected?: boolean;
}

// offlineServersFromDestroyError returns the servers a refused destroy asks the
// owner to confirm as gone (the first request names them, and a confirmation
// that left one out names it again); empty for any other error.
export function offlineServersFromDestroyError(
  details: unknown,
): OfflineStackServer[] {
  return destroyRefusalServers(details, [
    "server_absence_confirmation_required",
    "offline_removal_unconfirmed_server",
  ]);
}

// guardServersFromDestroyError returns the servers whose Guard must be updated
// before a Modern Homelab can be deleted (refused before anything changed).
export function guardServersFromDestroyError(
  details: unknown,
): OfflineStackServer[] {
  return destroyRefusalServers(details, ["guard_update_required"]);
}

function destroyRefusalServers(
  details: unknown,
  reasons: readonly string[],
): OfflineStackServer[] {
  if (typeof details !== "object" || details === null) return [];
  const { reason_code: reason, servers } = details as {
    reason_code?: unknown;
    servers?: unknown;
  };
  if (typeof reason !== "string" || !reasons.includes(reason)) return [];
  if (!Array.isArray(servers)) return [];
  return servers.flatMap((server): OfflineStackServer[] => {
    if (typeof server !== "object" || server === null) return [];
    const { id, name, disconnected } = server as Record<
      string,
      unknown
    >;
    if (typeof id !== "string" || id === "") return [];
    return [
      {
        id,
        name: typeof name === "string" && name !== "" ? name : id,
        disconnected: disconnected === true,
      },
    ];
  });
}

/**
 * A homelab on a server kombify leases at a provider, as the destroy decides
 * it: a recorded lease or a managed choice of server. Every other homelab runs
 * on the owner's own servers, which a deletion never deletes.
 */
export function isManagedDeployment(deployment: KitDeployment): boolean {
  const value = (field: string | undefined) =>
    (field ?? "").trim().toLowerCase();
  return (
    value(deployment.lease_id) !== "" ||
    value(deployment.provider_id) !== "" ||
    value(deployment.server_provisioning_mode) === "kombify-cloud" ||
    ["monthly-runtime", "managed-cloud"].includes(
      value(deployment.server_mode),
    ) ||
    value(deployment.runtime_lane) === "monthly-runtime"
  );
}

/** A Modern Homelab (one server at home, one Cloud server). */
export function isModernDeployment(deployment: KitDeployment): boolean {
  return [
    deployment.stackkit_id,
    deployment.catalog_ref,
    deployment.stackkit_catalog_ref,
  ].some((ref) => (ref ?? "").trim().toLowerCase() === "modern-homelab");
}

/** State of one removal step on one server of a Modern Homelab deletion. */
export type ModernTeardownStepState =
  | "pending"
  | "removed"
  | "none"
  | "gone"
  | "not_bound"
  | "failed";

/**
 * One server's row of a Modern Homelab deletion. `access` (the Cloud server's
 * access to the home network, revoked on the home server) is on the home row.
 */
export interface ModernTeardownServer {
  role: "home" | "cloud";
  serverId?: string;
  access?: ModernTeardownStepState;
  link: ModernTeardownStepState;
  workloads: ModernTeardownStepState;
  reason?: string;
}

const MODERN_TEARDOWN_STATES: readonly ModernTeardownStepState[] = [
  "pending",
  "removed",
  "none",
  "gone",
  "not_bound",
  "failed",
];

function modernTeardownState(
  value: unknown,
): ModernTeardownStepState | undefined {
  return MODERN_TEARDOWN_STATES.find((state) => state === value);
}

// modernTeardownFromResult reads the per-server record a destroy job keeps
// under `modern_teardown`; empty for any other deletion.
export function modernTeardownFromResult(
  result: unknown,
): ModernTeardownServer[] {
  if (typeof result !== "object" || result === null) return [];
  const record = (result as { modern_teardown?: unknown }).modern_teardown;
  if (typeof record !== "object" || record === null) return [];
  const servers = (record as { servers?: unknown }).servers;
  if (!Array.isArray(servers)) return [];
  return servers.flatMap((server): ModernTeardownServer[] => {
    if (typeof server !== "object" || server === null) return [];
    const row = server as Record<string, unknown>;
    const role = row.role === "home" || row.role === "cloud" ? row.role : null;
    const link = modernTeardownState(row.link);
    const workloads = modernTeardownState(row.workloads);
    if (!role || !link || !workloads) return [];
    return [
      {
        role,
        serverId: typeof row.server_id === "string" ? row.server_id : undefined,
        access: modernTeardownState(row.access),
        link,
        workloads,
        reason: typeof row.reason === "string" ? row.reason : undefined,
      },
    ];
  });
}

// homeAddressKeptFromResult reports a finished deletion that only removed the
// entry of a homelab on a detached server, which keeps its own kombify.me
// address.
export function homeAddressKeptFromResult(result: unknown): boolean {
  return (
    (result as { home_address_kept?: unknown } | null)?.home_address_kept ===
    true
  );
}

// keptAddressFromDestroyError reports, for a refused destroy, whether the
// homelab keeps its own kombify.me address and whether it can be given up here.
export function keptAddressFromDestroyError(details: unknown): {
  kept: boolean;
  releasable: boolean;
} {
  const { keeps_address: kept, can_release_address: releasable } = (details ??
    {}) as Record<string, unknown>;
  return { kept: kept === true, releasable: releasable === true };
}

export async function getStackOperations(
  stackId: string,
): Promise<StackOperationsPayload> {
  const encoded = encodeURIComponent(stackId);
  const payload = await apiRequest<StackOperationsPayloadWire>(
    "GET",
    `/api/v1/stacks/${encoded}/operations`,
  );
  return {
    ...payload,
    servers: payload.servers.map(normalizeStackOperationServer),
    retiredServers: payload.retiredServers?.map(normalizeStackOperationServer),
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

export async function getStackServerDetails(
  stackId: string,
  serverId: string,
): Promise<StackServerDetailsPayload> {
  const payload = await apiRequest<StackServerDetailsPayloadWire>(
    "GET",
    `/api/v1/stacks/${encodeURIComponent(stackId)}/servers/${encodeURIComponent(
      serverId,
    )}`,
  );
  return {
    ...payload,
    server: normalizeStackOperationServer(payload.server),
  };
}

export async function assignStackWorker(
  stackId: string,
  workerId: string,
): Promise<AssignStackWorkerResponse> {
  const payload = await apiRequest<AssignStackWorkerResponseWire>(
    "POST",
    `/api/v1/stacks/${encodeURIComponent(stackId)}/workers/${encodeURIComponent(
      workerId,
    )}/assign`,
  );
  const { server, ...result } = payload;
  return {
    ...result,
    server: normalizeStackOperationServer(server),
  };
}

export async function addManagedRuntimeServer(
  stackId: string,
  req: AddManagedRuntimeServerRequest,
  idempotencyKey: string,
): Promise<AddManagedRuntimeServerResponse> {
  return apiRequest<AddManagedRuntimeServerResponse>(
    "POST",
    `/api/v1/stacks/${encodeURIComponent(stackId)}/managed-runtimes`,
    JSON.stringify(req),
    undefined,
    { "Idempotency-Key": idempotencyKey },
  );
}

function monthlyRuntimePath(
  leaseId: string,
  suffix = "",
  tenantId?: string,
  extraQuery: Record<string, string | number | undefined> = {},
): string {
  const encoded = encodeURIComponent(leaseId);
  const params = new URLSearchParams();
  if (tenantId) params.set("tenant_id", tenantId);
  for (const [key, value] of Object.entries(extraQuery)) {
    if (value !== undefined) params.set(key, String(value));
  }
  const serialized = params.toString();
  const query = serialized ? `?${serialized}` : "";
  return `/api/v1/monthly-runtimes/${encoded}${suffix}${query}`;
}

/**
 * Status-returning monthly-runtime endpoints (start / stop / decommission /
 * reconnect / ssh-info). They share a single
 * `(leaseId, tenantId?)` signature and a {@link MonthlyRuntimeStatus} payload,
 * so the public functions below are generated from this table rather than
 * hand-duplicated. Each entry pins the exact HTTP method + path suffix.
 */
const MONTHLY_RUNTIME_STATUS_ACTIONS = {
  startMonthlyRuntime: ["POST", "/start"],
  stopMonthlyRuntime: ["POST", "/stop"],
  decommissionMonthlyRuntime: ["POST", "/decommission", 190_000],
  reconnectMonthlyRuntime: ["POST", "/reconnect"],
  getMonthlyRuntimeSSHInfo: ["GET", "/ssh"],
} as const satisfies Record<string, readonly [string, string, number?]>;

type MonthlyRuntimeStatusAction = (
  leaseId: string,
  tenantId?: string,
) => Promise<MonthlyRuntimeStatus>;

const monthlyRuntimeStatusActions = Object.fromEntries(
  Object.entries(MONTHLY_RUNTIME_STATUS_ACTIONS).map(
    ([name, [method, suffix, timeoutMs]]) => [
      name,
      (leaseId: string, tenantId?: string) =>
        apiRequest<MonthlyRuntimeStatus>(
          method,
          monthlyRuntimePath(leaseId, suffix, tenantId),
          undefined,
          timeoutMs,
        ),
    ],
  ),
) as Record<
  keyof typeof MONTHLY_RUNTIME_STATUS_ACTIONS,
  MonthlyRuntimeStatusAction
>;

export const startMonthlyRuntime =
  monthlyRuntimeStatusActions.startMonthlyRuntime;
export const stopMonthlyRuntime =
  monthlyRuntimeStatusActions.stopMonthlyRuntime;
export const decommissionMonthlyRuntime =
  monthlyRuntimeStatusActions.decommissionMonthlyRuntime;
export const reconnectMonthlyRuntime =
  monthlyRuntimeStatusActions.reconnectMonthlyRuntime;
export const getMonthlyRuntimeSSHInfo =
  monthlyRuntimeStatusActions.getMonthlyRuntimeSSHInfo;

export async function forceDecommissionMonthlyRuntime(
  leaseId: string,
  tenantId?: string,
): Promise<MonthlyRuntimeStatus> {
  return apiRequest<MonthlyRuntimeStatus>(
    "POST",
    monthlyRuntimePath(leaseId, "/decommission", tenantId),
    JSON.stringify({ force: true } satisfies MonthlyRuntimeActionOptions),
    190_000,
  );
}

export async function resolveMonthlyRuntimeCustody(
  leaseId: string,
  tenantId?: string,
): Promise<MonthlyRuntimeStatus> {
  return apiRequest<MonthlyRuntimeStatus>(
    "POST",
    monthlyRuntimePath(leaseId, "/resolve-custody", tenantId),
    JSON.stringify({ provider_cleanup_confirmed: true }),
  );
}

export async function getMonthlyRuntimeCleanupReadback(
  leaseId: string,
  tenantId?: string,
): Promise<MonthlyRuntimeCleanupReadback> {
  return apiRequest<MonthlyRuntimeCleanupReadback>(
    "GET",
    monthlyRuntimePath(leaseId, "/cleanup-readback", tenantId),
  );
}

export async function recreateMonthlyRuntime(
  leaseId: string,
  idempotencyKey: string,
  tenantId?: string,
): Promise<AddManagedRuntimeServerResponse> {
  return apiRequest<AddManagedRuntimeServerResponse>(
    "POST",
    monthlyRuntimePath(leaseId, "/recreate", tenantId),
    JSON.stringify({ confirmed: true }),
    undefined,
    { "Idempotency-Key": idempotencyKey },
  );
}

/**
 * Whether the account's plan includes a managed server. `none` is the verified
 * answer that its signed budget holds zero (a plan can carry the managed
 * runtime features and still include no server). A tier refusal is specific
 * to the selected size. `unknown` is an inconclusive check.
 */
export type ManagedServerAllowance =
  | "included"
  | "none"
  | "tier_required"
  | "unknown";

/**
 * Asks the read-only authority preflight of a managed server create
 * (`GET /api/v1/managed-runtimes/authority`), which checks the signed
 * `cloud.runtime.credits` budget and reserves nothing.
 */
export async function readManagedServerAllowance(
  providerId: ManagedProviderID,
  offeringId: RuntimeOfferingID,
): Promise<ManagedServerAllowance> {
  const query = new URLSearchParams({
    provider_id: providerId,
    runtime_offering_id: offeringId,
  });
  try {
    const proof = await apiRequest<Record<string, unknown>>(
      "GET",
      `/api/v1/managed-runtimes/authority?${query}`,
    );
    return proof?.provider_id === providerId &&
      proof.budget_key === "cloud.runtime.credits" &&
      proof.decision_source ===
        "edge_v2_entitlement+signed_budget:cloud.runtime.credits#managed_servers" &&
      proof.request_bound === true &&
      proof.admission_preflight === true
      ? "included"
      : "unknown";
  } catch (err) {
    const details =
      err instanceof ApiRequestError && err.status === 403
        ? (err.details as { reason_code?: unknown; limit?: unknown } | null)
        : null;
    if (details?.reason_code === "offering_tier_entitlement_required")
      return "tier_required";
    // A full budget answers with the same reason and its limit above zero.
    return details?.reason_code === "max_servers_reached" && details.limit === 0
      ? "none"
      : "unknown";
  }
}

export async function getMonthlyRuntimeOfferings(): Promise<
  MonthlyRuntimeOffering[]
> {
  return apiRequest<MonthlyRuntimeOffering[]>(
    "GET",
    "/api/v1/monthly-runtimes/offerings",
  );
}

/** Provider-wide availability for fresh managed server creation. */
export interface ManagedProviderAvailability {
  state: "available" | "unavailable" | "unknown";
  reason_code?: string;
  checked_at?: string;
  retry_at?: string;
}

/** Homelab's create protection for one provider and region of the account. */
export interface ManagedCreationPause {
  provider_id: string;
  region: string;
  state: "ready" | "paused" | "probe_in_flight" | "outcome_unknown";
  reason_code: string;
  consecutive_failures: number;
  retry_at?: string;
  last_failure?: { code: string; at: string };
  recovery:
    | "none"
    | "automatic_after_cooldown"
    | "wait_for_current_create"
    | "reconcile_existing_create";
  policy: {
    threshold: number;
    window_seconds: number;
    cooldown_seconds: number;
  };
  provider_availability?: ManagedProviderAvailability;
}

export async function getManagedCreationPause(
  providerId: string,
  region: string,
  offeringId?: string,
): Promise<ManagedCreationPause> {
  const query = new URLSearchParams({ provider_id: providerId, region });
  if (offeringId) query.set("offering_id", offeringId);
  return apiRequest<ManagedCreationPause>(
    "GET",
    `/api/v1/runtime/creation-pauses?${query}`,
  );
}

// ============================================================================
// Stack Spec Import/Export API
// ============================================================================

/**
 * Validate a stack-spec.yaml or legacy kombination.yaml before importing.
 * @param content - The YAML or JSON content to validate
 */
export async function validateKombinationImport(
  content: string,
): Promise<ImportValidationResult> {
  return postYamlSpec<ImportValidationResult>(
    "Validate import",
    "/api/v1/stacks/import/validate",
    content,
  );
}

/**
 * Import a stack-spec.yaml or legacy kombination.yaml and create a new stack.
 * Triggers the same flow as the config wizard (animated creating page)
 * @param content - The YAML or JSON content to import
 */
export async function importKombinationSpec(
  content: string,
): Promise<ImportResult> {
  return postYamlSpec<ImportResult>("Import", "/api/v1/stacks/import", content);
}

/**
 * Export a stack configuration as stack-spec.yaml.
 * @param kitDeploymentId - The kit deployment ID to export
 * @param format - The desired format (yaml or json)
 */
export async function exportKombinationSpec(
  kitDeploymentId: string,
  format: "yaml" | "json" = "yaml",
): Promise<ExportResult> {
  const acceptHeader =
    format === "yaml" ? "application/yaml" : "application/json";

  const exportPath = `/api/v1/stacks/${encodeURIComponent(kitDeploymentId)}/export`;
  const response = await fetchWithSessionRenewal(
    () =>
      fetch(exportPath, {
        method: "GET",
        credentials: "include",
        headers: {
          Accept: acceptHeader,
        },
      }),
    {
      viaGateway: false,
      url: exportPath,
      method: "GET",
      pendingMessage: tr("sessionRenewal.pending"),
    },
  );

  if (!response.ok) {
    throw await parseApiErrorResponse(response, {
      action: "Export",
      method: "GET",
    });
  }

  // For YAML format, we get the raw content
  if (format === "yaml") {
    const content = await response.text();
    assertNotHtmlResponse(response, content, "GET");
    return {
      content,
      format: "yaml",
      kit_deployment_id: kitDeploymentId,
      exported_at: new Date().toISOString(),
    };
  }

  // For JSON, we get a structured response
  const text = await response.text();
  assertNotHtmlResponse(response, text, "GET");

  const data = unwrapApiEnvelope<{
    stack_spec?: Record<string, unknown>;
    kombination?: Record<string, unknown>;
    kit_deployment_id: string;
    exported_at?: string;
  }>(JSON.parse(text));
  const exportedSpec = data.stack_spec ?? data.kombination;
  return {
    content: JSON.stringify(exportedSpec, null, 2),
    format: "json",
    kit_deployment_id: data.kit_deployment_id,
    exported_at: data.exported_at || new Date().toISOString(),
  };
}
