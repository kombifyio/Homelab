import { tr } from "#lib/i18n.svelte.js";
import { sanitizeSensitiveText } from "#lib/security/sensitive-data.js";
import { getJob } from "#lib/api/jobs.js";
import { renewNodePairing } from "#lib/api/pairing.js";
import {
  getCanonicalServer,
  listCanonicalServers,
  type CanonicalServer,
} from "#lib/api/registry.js";
import { getWorkerRegistryUrl } from "#lib/api/tunnel.js";
import { getGuardBinaryPins } from "#lib/api/workers.js";
import {
  authoritativeConnectRemoteReady,
  selectGuardConnectedServer,
  serverHasFreshGuardHeartbeat,
} from "#lib/wizard/guard-connection.js";
import { getTroubleshootingForError } from "#lib/wizard/provider-errors.js";
import { asRecord, normalizeJobResult } from "../creation-results.js";
import { applyPlannedServerTarget } from "./adoption.js";
import { derived } from "./derived.svelte.js";
import { state } from "./state.svelte.js";
import {
  CONNECT_REMOTE_GUARD_WAIT_MS,
  CONNECTION_POLL_INTERVAL,
  GUARD_HEARTBEAT_FRESH_MS,
  GUARD_HEARTBEAT_FUTURE_SKEW_MS,
} from "./types.js";

// The reason of a failed SSH connection in the person's language. A reason
// this page does not know keeps the job's own words.
export function remoteEnrollmentFailureText(job: {
  error?: string;
  message?: string;
}): string {
  const raw = [job.error, job.message].filter(Boolean).join("\n");
  state.homelabUnreachable = raw.includes("remote_ssh_homelab_unreachable");
  state.sshSignInRejected =
    /remote_ssh_(auth_failed|sudo_refused)|unable to authenticate/.test(raw);
  if (state.homelabUnreachable) return tr("connect.reach.title");
  if (
    state.sshSignInRejected ||
    /remote_ssh_(not_ready|host_key_changed)/.test(raw)
  ) {
    const known = getTroubleshootingForError(raw);
    return `${known.message}. ${known.details} ${known.steps.join(" ")}`;
  }
  return sanitizeSensitiveText(
    raw || tr("ui.stacksCreatingCreation-controller.remoteSSHEnrollmentFailed"),
  );
}

export async function loadConnectCommand(): Promise<void> {
  state.registryConnectCommand = "";
  state.connectAddressMissing = false;
  const registry = await getWorkerRegistryUrl();
  state.connectAddressMissing = registry.address_missing === true;
  state.serverUrl = registry.url;
  state.registryConnectCommand = registry.connect_command;
  state.lanBridge = registry.lan_pin
    ? { url: registry.url, pin: registry.lan_pin }
    : null;
}

// loadBinaryPins fails closed: without a trusted Guard binary digest the
// person sees why there is no command instead of an unpinned one.
export async function loadBinaryPins(): Promise<void> {
  try {
    state.binaryPin = await getGuardBinaryPins();
  } catch {
    state.binaryPin = "";
  }
  if (!state.binaryPin && !state.pageDestroyed && derived.showInstallCommand) {
    state.pairingRecoveryError = tr(
      "ui.substrateEnrollment.aConnectionCommandCouldNot",
    );
  }
}

function usesAuthoritativeConnectRemoteTarget(): boolean {
  return (
    state.serverProvisioningMode === "connect-remote" &&
    Boolean(state.plannedServerId.trim())
  );
}

function guardHeartbeatFreshness() {
  return {
    connectionClock: state.connectionClock,
    freshMs: GUARD_HEARTBEAT_FRESH_MS,
    futureSkewMs: GUARD_HEARTBEAT_FUTURE_SKEW_MS,
    pairingStartedAt: state.pairingStartedAt,
  };
}

export function hasFreshGuardHeartbeat(server: CanonicalServer): boolean {
  return serverHasFreshGuardHeartbeat(
    server,
    state.stackId,
    guardHeartbeatFreshness(),
  );
}

export function selectConnectedServer(
  servers: CanonicalServer[],
): CanonicalServer | null {
  return selectGuardConnectedServer({
    servers,
    stackId: state.stackId,
    creationOperation: state.creationOperation,
    existingServerBaselineKnown: state.existingServerBaselineKnown,
    existingServerIds: state.existingServerIds,
    expectedDeviceName: state.expectedDeviceName,
    remoteServerHost: state.remoteServerHost,
    ...guardHeartbeatFreshness(),
  });
}

export function stopRemoteEnrollmentPolling(): void {
  if (state.remoteEnrollmentPollingInterval) {
    clearInterval(state.remoteEnrollmentPollingInterval);
    state.remoteEnrollmentPollingInterval = null;
  }
}

export function stopConnectionPolling(): void {
  if (state.connectionPollingInterval) {
    clearInterval(state.connectionPollingInterval);
    state.connectionPollingInterval = null;
  }
}

export function expireConnectedServerWithoutFreshHeartbeat(): void {
  if (!state.connectedServer || hasFreshGuardHeartbeat(state.connectedServer)) {
    return;
  }
  state.connectedServer = null;
  state.connectionPollError = tr(
    "ui.stacksCreatingCreation-controller.thePreviouslyVerifiedGuardHeartbeat",
  );
}

function maybeExpireConnectRemoteGuardWait(): void {
  if (
    !usesAuthoritativeConnectRemoteTarget() ||
    !derived.remoteEnrollmentSucceeded ||
    state.connectedServer ||
    !state.guardConnectionWaitStartedAt
  ) {
    return;
  }
  if (
    Date.now() - state.guardConnectionWaitStartedAt <
    CONNECT_REMOTE_GUARD_WAIT_MS
  ) {
    return;
  }
  state.connectionPollError = tr(
    "ui.stacksCreatingCreation-controller.guardHasNotReportedA",
  );
}

function guardConnectionPollingReady(): boolean {
  if (state.backendCompleted) return true;
  return (
    state.serverProvisioningMode === "connect-remote" &&
    derived.remoteEnrollmentSucceeded
  );
}

async function pollAuthoritativeConnectRemoteServer(): Promise<void> {
  const server = await getCanonicalServer(state.plannedServerId);
  state.connectionPollError = "";
  if (
    authoritativeConnectRemoteReady(
      server,
      state.plannedServerId,
      state.stackId,
      guardHeartbeatFreshness(),
    )
  ) {
    state.connectedServer = server;
    state.registrationToken = "";
    return;
  }
  if (state.connectedServer) {
    expireConnectedServerWithoutFreshHeartbeat();
  }
  maybeExpireConnectRemoteGuardWait();
}

export async function pollGuardConnection(): Promise<void> {
  // Advance and apply the local heartbeat TTL even while an earlier registry
  // request is still in flight. A hung or failing projection must never keep
  // a cached connection claim alive beyond the canonical freshness window.
  state.connectionClock = Date.now();
  expireConnectedServerWithoutFreshHeartbeat();
  if (
    !derived.agentPairingRequired ||
    !guardConnectionPollingReady() ||
    !state.stackId ||
    state.connectionPollingInProgress
  ) {
    return;
  }
  state.connectionPollingInProgress = true;
  try {
    if (usesAuthoritativeConnectRemoteTarget()) {
      await pollAuthoritativeConnectRemoteServer();
      return;
    }
    const servers = await listCanonicalServers(state.stackId || undefined);
    state.connectionPollError = "";
    const nextConnectedServer = selectConnectedServer(servers);
    if (nextConnectedServer) {
      state.connectedServer = nextConnectedServer;
      state.registrationToken = "";
    } else if (state.connectedServer) {
      expireConnectedServerWithoutFreshHeartbeat();
    }
  } catch {
    state.connectionPollError = usesAuthoritativeConnectRemoteTarget()
      ? tr("ui.stacksCreatingCreation-controller.theReservedNodeCouldNot")
      : tr("ui.stacksCreatingCreation-controller.theNodeProjectionCouldNot");
  } finally {
    state.connectionPollingInProgress = false;
  }
}

export function startConnectionPolling(): void {
  if (
    !derived.agentPairingRequired ||
    !guardConnectionPollingReady() ||
    state.connectionPollingInterval
  ) {
    return;
  }
  void pollGuardConnection();
  state.connectionPollingInterval = setInterval(
    pollGuardConnection,
    CONNECTION_POLL_INTERVAL,
  );
}

export function startRemoteEnrollmentPolling(): void {
  if (
    state.serverProvisioningMode !== "connect-remote" ||
    !state.pairingJobId ||
    derived.remoteEnrollmentSucceeded ||
    state.remoteEnrollmentFailed ||
    state.remoteEnrollmentPollingInterval
  ) {
    return;
  }
  void pollRemoteEnrollmentJob();
  state.remoteEnrollmentPollingInterval = setInterval(
    pollRemoteEnrollmentJob,
    CONNECTION_POLL_INTERVAL,
  );
}

export async function recoverPairingCommand(): Promise<void> {
  if (
    state.pairingRecoveryBusy ||
    !state.stackId ||
    !derived.showInstallCommand
  ) {
    return;
  }
  state.pairingRecoveryBusy = true;
  state.pairingRecoveryError = "";
  try {
    await loadConnectCommand();
    if (derived.installerConnects && !state.binaryPin) await loadBinaryPins();
    const job = await getJob(state.pairingJobId || state.jobId);
    const metadata = normalizeJobResult(job.result);
    const pairing = await renewNodePairing(state.stackId, metadata || {});
    if (state.pageDestroyed) return;
    state.registrationToken = pairing.token;
    state.pairingTokenExpiresAt = pairing.expires_at;
    state.pairingTokenIssued = true;
    if (!state.pairingStartedAt) {
      state.pairingStartedAt = new Date().toISOString();
    }
  } catch (error) {
    state.pairingRecoveryError = sanitizeSensitiveText(
      error instanceof Error
        ? error.message
        : tr(
            "ui.stacksCreatingCreation-controller.couldNotPrepareTheConnection",
          ),
    );
  } finally {
    state.pairingRecoveryBusy = false;
  }
}

export function ensurePairingCommandPrepared(): void {
  if (
    state.pairingRecoveryBusy ||
    state.registrationToken ||
    !derived.showInstallCommand ||
    state.serverProvisioningMode === "connect-remote" ||
    !state.stackId ||
    !state.backendCompleted ||
    !derived.agentPairingRequired ||
    state.connectedServer
  ) {
    return;
  }
  void recoverPairingCommand();
}

export async function pollRemoteEnrollmentJob(): Promise<void> {
  if (
    state.serverProvisioningMode !== "connect-remote" ||
    !state.pairingJobId
  ) {
    return;
  }
  try {
    const job = await getJob(state.pairingJobId);
    if (!job) return;
    state.remoteEnrollmentState = job.state || state.remoteEnrollmentState;
    state.remoteEnrollmentStep =
      job.step || job.current_step || state.remoteEnrollmentStep;
    state.remoteEnrollmentMessage =
      job.message ||
      state.remoteEnrollmentMessage ||
      tr("ui.stacksCreatingCreationRunStatus.connectingToYourNodeOver");
    state.remoteEnrollmentProgress =
      typeof job.progress === "number"
        ? job.progress
        : state.remoteEnrollmentProgress;
    if (job.state === "failed" || job.state === "error") {
      state.remoteEnrollmentFailed = true;
      state.pairingRecoveryError = remoteEnrollmentFailureText(job);
      return;
    }
    if (job.state === "completed" || job.state === "success") {
      state.remoteEnrollmentState = job.state;
      state.remoteEnrollmentFailed = false;
      const resultRecord = asRecord(job.result) ?? {};
      applyPlannedServerTarget(resultRecord);
      stopRemoteEnrollmentPolling();
      if (
        state.creationOperation === "add-server" &&
        state.pairingJobId === state.jobId
      ) {
        state.backendCompleted = true;
      }
      if (!state.pairingStartedAt) {
        state.pairingStartedAt = new Date().toISOString();
      }
      if (!state.guardConnectionWaitStartedAt) {
        state.guardConnectionWaitStartedAt = Date.now();
      }
      startConnectionPolling();
    }
  } catch (error) {
    state.pairingRecoveryError = sanitizeSensitiveText(
      error instanceof Error
        ? error.message
        : tr("ui.stacksCreatingCreation-controller.couldNotCheckRemoteSSH"),
    );
  }
}
