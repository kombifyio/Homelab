import { getJob, listJobs } from "#lib/api/jobs.js";
import {
  getActiveWizardRun,
  wizardRunNeedsAttention,
} from "#lib/api/wizardRuns.js";
import { listCanonicalServers } from "#lib/api/registry.js";
import { readApplianceReceipt } from "#lib/wizard/rollout-continuation.js";
import {
  resolvePlannedServerTarget,
  restoreJoinServerBaseline,
} from "#lib/wizard/guard-connection.js";
import {
  createAddServerTaskList,
  createRuntimeTaskList,
  type DeploymentRequirements,
  type Task,
} from "#lib/wizard/index.js";
import {
  extractModernLinkFailure,
  extractModernRollout,
  modernFailureServerIds,
} from "#lib/wizard/modern-rollout.js";
import {
  asRecord,
  extractLeaseSummary,
  extractStackKitIdentityHandoff,
  getBoolean,
  getString,
  isServerProvisioningMode,
  normalizeCreationOperation,
  normalizeJobResult,
  type RuntimeProofEntry,
} from "../creation-results.js";
import { state } from "./state.svelte.js";
import { runtimeTaskIds } from "./types.js";

export function replaceTaskListIfShapeChanged(next: Task[]): void {
  const currentIds = state.tasks.map((task) => task.id).join("|");
  const nextIds = next.map((task) => task.id).join("|");
  if (currentIds !== nextIds) {
    state.tasks = next;
  }
}

export function ensureRuntimeTaskList(): void {
  if (state.creationOperation === "add-server") {
    replaceTaskListIfShapeChanged(
      createAddServerTaskList(state.serverProvisioningMode),
    );
    return;
  }
  const hasRuntimeTasks = state.tasks.some((task) =>
    runtimeTaskIds.has(task.id),
  );
  if (!hasRuntimeTasks) {
    state.tasks = createRuntimeTaskList();
  }
}

export function syncTaskListForOperation(): void {
  if (state.creationOperation === "add-server") {
    replaceTaskListIfShapeChanged(
      createAddServerTaskList(state.serverProvisioningMode),
    );
    return;
  }
  if (state.serverProvisioningMode === "kombify-cloud") {
    ensureRuntimeTaskList();
  }
}

export function applyJoinServerBaseline(existingServerIdsValue: unknown): void {
  const baseline = restoreJoinServerBaseline(existingServerIdsValue);
  if (!baseline.known) return;
  state.existingServerBaselineKnown = true;
  state.existingServerIds = baseline.ids;
}

export function applyPlannedServerTarget(
  source: Record<string, unknown>,
): void {
  const next = resolvePlannedServerTarget(source);
  if (next) state.plannedServerId = next;
}

// Names the servers a Modern failure sentence or a Docker receipt speaks of.
export async function loadModernServerNames(): Promise<void> {
  const failure = state.modernLinkFailure;
  if (!state.stackId) return;
  const ids = [
    ...(failure ? modernFailureServerIds(failure, state.modernRollout) : []),
    ...Object.keys(state.dockerReceipts),
  ];
  if (ids.every((id) => state.modernServerNames[id])) return;
  try {
    const servers = await listCanonicalServers(state.stackId);
    const names: Record<string, string> = { ...state.modernServerNames };
    for (const server of servers) {
      if (server.id && server.name) names[server.id] = server.name;
    }
    state.modernServerNames = names;
  } catch {
    // Without the names the failure keeps its general help.
  }
}

export function applyJobResult(result: Record<string, unknown>): void {
  // A directly issued token keeps its own expiry; jobs carry only metadata.
  if (
    !state.pairingTokenIssued &&
    (!state.pairingJobId || state.pairingJobId === state.jobId)
  ) {
    state.pairingTokenExpiresAt =
      getString(result, ["token_expires_at"]) || state.pairingTokenExpiresAt;
  }
  state.expectedDeviceName =
    state.expectedDeviceName || getString(result, ["server_remote_host"]);
  state.stackId = getString(result, ["stack_id"]) || state.stackId;
  state.runtimePhase = getString(result, ["runtime_phase"]);
  const nextServerId = getString(result, ["runtime_server_id"]);
  if (nextServerId) state.pendingHomeAddressServerId = nextServerId;
  const nextHomeEmail = getString(result, ["home_address_email"]);
  if (nextHomeEmail && !state.pendingHomeAddressEmail) {
    state.pendingHomeAddressEmail = nextHomeEmail;
  }
  if (state.runtimePhase !== "awaiting_home_address") {
    state.pendingHomeAddressConfirmed = false;
    state.pendingHomeAddressError = "";
  }
  state.verificationStatus = getString(result, ["verification_status"]);
  state.stackKitHandoff = extractStackKitIdentityHandoff(result);
  state.modernRollout = extractModernRollout(result);
  state.modernLinkFailure = extractModernLinkFailure(result);
  const firstSetupRefusal = asRecord(result.first_setup_refusal) ?? {};
  state.firstSetupRefusal = getString(firstSetupRefusal, ["reason_code"]);
  state.firstSetupChanged = getString(firstSetupRefusal, ["changed"]);
  state.firstSetupModern = firstSetupRefusal.modern === true;
  state.dockerReceipts = asRecord(result.container_runtime_receipts) ?? {};
  void loadModernServerNames();
  const nextLease = extractLeaseSummary(result);
  state.lease = nextLease;
  state.creationOperation =
    normalizeCreationOperation(getString(result, ["creation_operation"])) ||
    (result.managed_runtime_addition === true ? "add-server" : "") ||
    state.creationOperation;

  const mode = getString(result, ["server_provisioning_mode"]);
  if (isServerProvisioningMode(mode)) {
    state.serverProvisioningMode = mode;
    if (mode === "kombify-cloud" && state.creationOperation === "stack") {
      ensureRuntimeTaskList();
    }
  }
  syncTaskListForOperation();

  const proof = asRecord(result.runtime_proof);
  state.runtimeProof = proof
    ? Object.fromEntries(
        Object.entries(proof)
          .map(([key, value]) => {
            const entry = asRecord(value);
            return entry ? [key, entry as RuntimeProofEntry] : null;
          })
          .filter((entry): entry is [string, RuntimeProofEntry] =>
            Boolean(entry),
          ),
      )
    : {};
  state.e2eProof = asRecord(result.e2e_proof);
  const simulationProof = asRecord(proof?.simulation);
  state.simulationPreviewStatus =
    getString(result, ["simulation_preview_status"]) ||
    getString(simulationProof, ["status"]) ||
    state.simulationPreviewStatus;
  state.simulationPreviewUrl =
    getString(result, ["simulation_preview_url"]) ||
    getString(simulationProof, ["preview_url"]) ||
    state.simulationPreviewUrl;
  state.simulationPreviewExpiresAt =
    getString(result, ["simulation_preview_expires_at"]) ||
    getString(simulationProof, ["expires_at"]) ||
    state.simulationPreviewExpiresAt;

  const backendRequirements = asRecord(result.requirements);
  if (backendRequirements) {
    state.requirements =
      backendRequirements as unknown as DeploymentRequirements;
  }
  applyJoinServerBaseline(result.existing_server_ids);
  applyPlannedServerTarget(result);
}

// The owner-scoped run ledger is the Wizard resume authority. Explicit URL
// parameters identify an immediate handoff; a dashboard resume without
// parameters adopts only a run that still needs attention.
export async function adoptActiveWizardRun(
  expectedJobId = "",
): Promise<boolean> {
  try {
    const run = await getActiveWizardRun();
    if (!run || (!expectedJobId && !wizardRunNeedsAttention(run))) {
      return false;
    }
    const result = (run.result ?? {}) as Record<string, unknown>;
    state.applianceReceipt = readApplianceReceipt(result.appliance);
    const resume = asRecord(result.resume_context);
    const ledgerJobId = run.job_id || run.pairing_job_id || "";
    if (!ledgerJobId) return false;
    if (
      expectedJobId &&
      expectedJobId !== run.job_id &&
      expectedJobId !== run.pairing_job_id
    ) {
      return false;
    }
    state.jobId = ledgerJobId;
    state.stackId = state.stackId || run.kit_deployment_id || "";
    const resultName = typeof result.name === "string" ? result.name : "";
    if (resultName) state.stackName = resultName;
    if (result.kit_assignment_mode === "join") {
      state.creationOperation = "add-server";
    } else if (result.kit_assignment_mode === "extend") {
      state.creationOperation = "add-use-case";
    }
    const mode = getString(resume, ["server_provisioning_mode"]);
    if (isServerProvisioningMode(mode)) {
      state.serverProvisioningMode = mode;
    }
    state.remoteServerHost =
      getString(resume, ["remote_server_host"]) || state.remoteServerHost;
    state.remoteServerUser =
      getString(resume, ["remote_server_user"]) || state.remoteServerUser;
    const remotePort = Number(resume?.remote_server_port ?? 0);
    if (Number.isInteger(remotePort) && remotePort > 0) {
      state.remoteServerPort = remotePort;
    }
    state.expectedDeviceName =
      getString(resume, ["expected_device_name"]) || state.expectedDeviceName;
    state.ownerSeedExpected = getBoolean(resume, ["owner_seed_expected"]);
    const ownerSummary = asRecord(resume?.owner_seed_summary);
    if (state.ownerSeedExpected && ownerSummary) {
      state.ownerSeedSummary = {
        email: getString(ownerSummary, ["email"]) || undefined,
        username: getString(ownerSummary, ["username"]) || undefined,
        displayName: getString(ownerSummary, ["display_name"]) || undefined,
        source: getString(ownerSummary, ["source"]) || undefined,
      };
    }
    if (Array.isArray(result.existing_server_ids)) {
      applyJoinServerBaseline(result.existing_server_ids);
    }
    applyPlannedServerTarget(result);
    if (run.pairing_job_id && run.pairing_job_id !== state.jobId) {
      state.pairingJobId = run.pairing_job_id;
    }
    if (run.pairing_job_id && !state.pairingStartedAt) {
      state.pairingStartedAt = run.updated_at || run.created_at || "";
    }
    return true;
  } catch (error) {
    console.warn("Active wizard-run lookup failed:", error);
    return false;
  }
}

// A retried first SSH connection hands over its pairing job alone. The setup it
// belongs to is the newest one of the same deployment. An added server has no
// setup job of its own: there the page follows the connection itself.
export async function adoptSetupJobOfPairing(): Promise<void> {
  if (state.jobId || !state.pairingJobId || !state.stackId) return;
  if (state.creationOperation !== "stack") {
    state.jobId = state.pairingJobId;
    return;
  }
  try {
    const setups = await listJobs({
      kitDeploymentId: state.stackId,
      type: "provision",
      limit: 1,
    });
    state.jobId = setups.items[0]?.id || state.pairingJobId;
  } catch {
    state.jobId = state.pairingJobId;
  }
}

// A run whose setup job has finished is no longer the active run, and that job
// does not say how the server connects. The pairing job does, so opening or
// reloading this page still shows the command for the owner's own server.
export async function adoptPairingTransport(): Promise<void> {
  if (state.serverProvisioningMode !== "legacy" || !state.pairingJobId) return;
  try {
    const job = await getJob(state.pairingJobId);
    const mode = getString(normalizeJobResult(job?.result), [
      "server_provisioning_mode",
    ]);
    if (isServerProvisioningMode(mode)) state.serverProvisioningMode = mode;
  } catch (error) {
    console.warn("Pairing job lookup failed:", error);
  }
}
