import type { CanonicalServer } from "#lib/api/registry.js";
import type { WizardApplianceReceipt } from "#lib/api/wizardRuns.js";
import type { CreationOperation } from "#lib/creation/core/index.js";
import {
  createTaskList,
  type DeploymentRequirements,
  type ServerProvisioningMode,
  type Task,
  type TaskTimeline,
} from "#lib/wizard/index.js";
import type {
  ModernLinkFailure,
  ModernRollout,
} from "#lib/wizard/modern-rollout.js";
import type {
  DegradedCompletion,
  LeaseSummary,
  OperationReferences,
  RuntimeProofEntry,
  StackKitIdentityHandoff,
} from "../creation-results.js";
import type {
  ConnectionIssue,
  LanBridge,
  OwnerSeedSummary,
  RepairTracker,
  ReportedOwnerProgress,
} from "./types.js";

export class CreationState {
  stackName = $state("");
  stackId = $state("");
  jobId = $state("");
  applianceReceipt = $state<WizardApplianceReceipt>();
  creationOperation = $state<CreationOperation>("stack");
  registrationToken = $state("");
  stackKitHandoff = $state<StackKitIdentityHandoff | null>(null);
  lease = $state<LeaseSummary | null>(null);

  // A Modern Homelab rollout: its running phase and, when it stopped, its
  // closed reason with the names of the servers that reason names.
  modernRollout = $state<ModernRollout | null>(null);
  /** Why a first setup stopped before it reached the server, "" otherwise. */
  firstSetupRefusal = $state("");
  firstSetupChanged = $state("");
  /** What preparing Docker added, by server ID, also when it failed. */
  dockerReceipts = $state<Record<string, unknown>>({});
  firstSetupModern = $state(false);
  modernLinkFailure = $state<ModernLinkFailure | null>(null);
  modernServerNames = $state<Record<string, string>>({});

  runtimePhase = $state("");
  pendingHomeAddressServerId = $state("");
  pendingHomeAddressEmail = $state("");
  pendingHomeAddressConfirmed = $state(false);
  pendingHomeAddressError = $state("");
  switchingPendingHomeOnly = $state(false);

  verificationStatus = $state("");
  runtimeProof = $state<Record<string, RuntimeProofEntry>>({});
  simulationPreviewStatus = $state("");
  simulationPreviewUrl = $state("");
  simulationPreviewExpiresAt = $state("");
  e2eProof = $state<Record<string, unknown> | null>(null);
  tasks = $state<Task[]>(createTaskList());
  latestJobMessage = $state("");
  jobState = $state("");
  jobWaitReason = $state("");
  jobNextResumeAt = $state("");
  jobResumeAvailableAt = $state("");
  jobResumeAvailable = $state(false);

  pollingInterval: ReturnType<typeof setInterval> | null = null;
  requirements = $state<DeploymentRequirements | null>(null);
  serverProvisioningMode = $state<ServerProvisioningMode | "legacy">("legacy");
  remoteServerHost = $state("");
  remoteServerUser = $state("");
  remoteServerPort = $state<number | null>(null);
  serverUrl = $state("");
  registryConnectCommand = $state("");
  // The private-LAN bridge pin applies only while serverUrl is that bridge.
  lanBridge = $state<LanBridge | null>(null);
  // The Guard binary pin set the install command carries; empty until the
  // control plane names a trusted digest, and no command is shown without it.
  binaryPin = $state("");
  connectAddressMissing = $state(false);
  copiedCommand = $state<string | null>(null);
  copiedErrorDetails = $state(false);
  showAllCommands = $state(false);
  backendCompleted = $state(false);
  jobType = $state("");

  // A completed rollout whose core applied while an independent component could
  // not be finished. It is a completion with attention, never a failure.
  degradedCompletion = $state<DegradedCompletion | null>(null);
  operationRefs = $state<OperationReferences>({ reasonCodes: [] });
  repairTrackers = $state<Record<string, RepairTracker>>({});
  repairPollTimers = new Map<string, ReturnType<typeof setTimeout>>();

  pairingTokenExpiresAt = $state("");
  pairingStartedAt = $state("");
  expectedDeviceName = $state("");
  plannedServerId = $state("");
  guardConnectionWaitStartedAt = $state(0);
  existingServerIds = new Set<string>();
  existingServerBaselineKnown = false;
  connectedServer = $state<CanonicalServer | null>(null);
  connectionPollError = $state("");
  connectionPollingInProgress = false;
  connectionPollingInterval: ReturnType<typeof setInterval> | null = null;
  remoteEnrollmentPollingInterval: ReturnType<typeof setInterval> | null = null;
  connectionClock = $state(Date.now());

  pairingJobId = $state("");
  remoteEnrollmentState = $state("");
  remoteEnrollmentFailed = $state(false);
  // Why the connection failed, when the job names a reason the page can act on.
  homelabUnreachable = $state(false);
  sshSignInRejected = $state(false);

  // The wizard seeded a Pocket ID owner (local or cloud-linked custom
  // bootstrap). Rollouts for such stacks must return the identity handoff.
  ownerSeedExpected = $state(false);
  ownerSeedSummary = $state<OwnerSeedSummary | null>(null);

  pollErrorCount = $state(0);
  // A poll the browser could not complete (network, gateway token, expired
  // session) says nothing about the job: it is shown as a banner and polling
  // continues, the task list stays as the backend last reported it.
  connectionIssue = $state<ConnectionIssue>("");
  nextPollAttemptAt = 0;
  streamRetryAttempt = 0;
  streamRetryTimer: ReturnType<typeof setTimeout> | null = null;

  // Job IDs are durable references; issued credentials stay in component memory.
  pairingTokenIssued = false;
  pairingRecoveryBusy = $state(false);
  pairingRecoveryError = $state("");
  remoteEnrollmentMessage = $state("");
  remoteEnrollmentStep = $state("");
  remoteEnrollmentProgress = $state(0);

  jobStreamClose: (() => void) | null = null;
  sseActive = false;
  pageDestroyed = false;
  pollingInProgress = $state(false);
  retryingRollout = $state(false);
  retryError = $state("");
  jobRetryable = $state<boolean | undefined>(undefined);

  // Ticks once per second so the phase timers and the time-weighted progress
  // bar keep moving between backend updates.
  progressClock = $state(Date.now());
  progressClockTimer: ReturnType<typeof setInterval> | null = null;
  taskTimelineMemo: TaskTimeline = {};

  // Where the apply stands among its runtime owners, as the pinned StackKits CLI
  // reports them on the job's live log. It belongs to one job: a retry or a
  // replacement job starts without it, and a StackKits release that reports no
  // owners leaves the time-based pacing in place.
  reportedOwnerProgress = $state<ReportedOwnerProgress | null>(null);
  ownerProgressRefreshing = false;
  // Once owner pacing is in use the bar only moves forward within the job.
  shownProgress: { jobId: string; value: number } | null = null;

  // If we can't derive a job id, the page must not pretend success.
  initError = $state<string | null>(null);
}

export const state = new CreationState();

/** What one job said about its first setup never speaks for the next job. */
export function resetFirstSetupOutcome(): void {
  state.firstSetupRefusal = "";
  state.firstSetupChanged = "";
  state.dockerReceipts = {};
}

export function resetStateFields(): void {
  resetFirstSetupOutcome();
  state.firstSetupModern = false;
  state.stackName = "";
  state.stackId = "";
  state.jobId = "";
  state.applianceReceipt = undefined;
  state.creationOperation = "stack";
  state.registrationToken = "";
  state.stackKitHandoff = null;
  state.lease = null;
  state.runtimePhase = "";
  state.pendingHomeAddressServerId = "";
  state.pendingHomeAddressEmail = "";
  state.pendingHomeAddressConfirmed = false;
  state.pendingHomeAddressError = "";
  state.switchingPendingHomeOnly = false;
  state.verificationStatus = "";
  state.runtimeProof = {};
  state.simulationPreviewStatus = "";
  state.simulationPreviewUrl = "";
  state.simulationPreviewExpiresAt = "";
  state.e2eProof = null;
  state.tasks = createTaskList();
  state.latestJobMessage = "";
  state.jobState = "";
  state.jobWaitReason = "";
  state.jobNextResumeAt = "";
  state.jobResumeAvailableAt = "";
  state.jobResumeAvailable = false;
  state.pollingInterval = null;
  state.requirements = null;
  state.serverProvisioningMode = "legacy";
  state.remoteServerHost = "";
  state.remoteServerUser = "";
  state.remoteServerPort = null;
  state.serverUrl = "";
  state.connectAddressMissing = false;
  state.lanBridge = null;
  state.copiedCommand = null;
  state.copiedErrorDetails = false;
  state.showAllCommands = false;
  state.backendCompleted = false;
  state.jobType = "";
  state.pairingTokenExpiresAt = "";
  state.pairingStartedAt = "";
  state.expectedDeviceName = "";
  state.plannedServerId = "";
  state.guardConnectionWaitStartedAt = 0;
  state.existingServerIds = new Set<string>();
  state.existingServerBaselineKnown = false;
  state.connectedServer = null;
  state.connectionPollError = "";
  state.connectionPollingInProgress = false;
  state.connectionPollingInterval = null;
  state.remoteEnrollmentPollingInterval = null;
  state.connectionClock = Date.now();
  state.ownerSeedExpected = false;
  state.ownerSeedSummary = null;
  state.pollErrorCount = 0;
  state.connectionIssue = "";
  state.taskTimelineMemo = {};
  state.pairingJobId = "";
  state.homelabUnreachable = false;
  state.sshSignInRejected = false;
  state.pairingTokenIssued = false;
  state.pairingRecoveryBusy = false;
  state.pairingRecoveryError = "";
  state.jobStreamClose = null;
  state.sseActive = false;
  state.pageDestroyed = false;
  state.pollingInProgress = false;
  state.retryingRollout = false;
  state.retryError = "";
  state.jobRetryable = undefined;
  state.initError = null;
}
