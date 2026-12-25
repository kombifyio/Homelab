import { tr } from "#lib/i18n.svelte.js";
import { goto } from "$app/navigation";
import { getClientBootstrap } from "#lib/client/bootstrap.js";
import { withSentry } from "#lib/observability/sentry-lazy.js";
import { sanitizeSensitiveText } from "#lib/security/sensitive-data.js";
import { companion } from "#lib/companion/ask.svelte.js";
import { getJob, listJobs, streamJobProgress } from "#lib/api/jobs.js";
import { useHomeOnlyAddress } from "#lib/api/server-home-address.js";
import { getRuntimeLogs } from "#lib/api/runtime-logs.js";
import { renewNodePairing } from "#lib/api/pairing.js";
import {
  deployStack,
  provisionStack,
  retryStackRollout,
  repairStackComponent,
  resumeStackEnrollment,
  resumeRemoteEnrollment,
  type StackJobAcceptedResponse,
} from "#lib/api/stacks.js";
import {
  getActiveWizardRun,
  wizardRunNeedsAttention,
  type WizardApplianceReceipt,
} from "#lib/api/wizardRuns.js";
import { ApiRequestError } from "#lib/api/client.js";
import type { CreationOperation } from "#lib/creation/core/index.js";
import { parseApiError } from "#lib/api/errors.js";
import {
  listCanonicalServers,
  getCanonicalServer,
  type CanonicalServer,
} from "#lib/api/registry.js";
import { getWorkerRegistryUrl } from "#lib/api/tunnel.js";
import { getGuardBinaryPins } from "#lib/api/workers.js";
import {
  resolveGuidance,
  retryDispatchFor,
} from "#lib/support/server-outcome.js";
import {
  buildOperationContextLines,
  createErrorAiHandoverContext,
  type ErrorAiHandoverContext,
  type ErrorAiOperationContext,
} from "#lib/support/error-handover.js";
import type { ViewContextDetails } from "#lib/view-context.js";
import {
  requiresGuardConnection,
  readApplianceReceipt,
} from "#lib/wizard/rollout-continuation.js";
import {
  restoreJoinServerBaseline,
  selectGuardConnectedServer,
  authoritativeConnectRemoteReady,
  resolvePlannedServerTarget,
  serverHasFreshGuardHeartbeat,
} from "#lib/wizard/guard-connection.js";
import { analyticsRelease, appVersion } from "#lib/config.js";
import { NEW_SERVER_CREATION_HREF } from "#lib/server-links.js";
import { authStore } from "#lib/stores/auth.svelte.js";
import {
  buildHomelabCreationEventProperties,
  createPostHogClient,
  toHomelabAnalyticsUser,
  type HomelabCreationEventInput,
} from "#lib/analytics/posthog.js";
import {
  type Task,
  type DeploymentRequirements,
  type ServerProvisioningMode,
  createTaskList,
  createRuntimeTaskList,
  createAddServerTaskList,
  updateTasksFromJob,
  updateTasksWithError,
  generateInstallerConnectCommand,
  parseManagedRuntimeProviderError,
  STEP_DETAILS,
  RUNTIME_TASKS,
  isPostLeaseRuntimeTask,
  isStackKitArtifactOrRoutingTask,
  computeGroupStatuses,
  computeOverallProgress,
  stampTaskTimeline,
  latestOwnerProgress,
  rolloutPaceShare,
  withOwnerProgress,
  type OwnerProgress,
  type TaskTimeline,
} from "#lib/wizard/index.js";
import { getTroubleshootingForError } from "#lib/wizard/provider-errors.js";
import { APPLY_TASK_ID } from "#lib/wizard/rollout-progress.js";
import {
  extractModernLinkFailure,
  extractModernRollout,
  modernFailureHelp,
  modernFailureServerIds,
  modernFailureText,
  modernInstallLabel,
  modernOutcome,
  withModernFailure,
  withModernPhase,
  type ModernLinkFailure,
  type ModernRollout,
} from "#lib/wizard/modern-rollout.js";
import {
  clearJoinWizardIdempotencyKeys,
  clearStackLifecycleRetryIdempotencyKey,
  mintStackLifecycleRetryIdempotencyKey,
} from "#lib/wizard/idempotency-keys.js";
import {
  asRecord,
  buildFailureDetails,
  buildFailureFallback,
  degradedComponentTitle,
  effectiveRepairStatus,
  extractDegradedCompletion,
  extractLeaseSummary,
  extractOperationReferences,
  markDegradedTasks,
  extractStackKitIdentityHandoff,
  formatNextResumeAt,
  getBoolean,
  getString,
  hasVerifiedRuntimeResult,
  isRunningJobStatus,
  isServerProvisioningMode,
  normalizeCreationOperation,
  normalizeJobResult,
  sanitizeSentrySummary,
} from "./creation-results.js";
import type {
  DegradedCompletion,
  DegradedComponent,
  DegradedRepairStatus,
  LeaseSummary,
  OperationReferences,
  RuntimeProofEntry,
  StackKitIdentityHandoff,
} from "./creation-results.js";

type RepairTracker = {
  status: DegradedRepairStatus | "requesting" | "denied";
  jobId?: string;
  message?: string;
};

export type DegradedComponentView = DegradedComponent & {
  repairStatus?: DegradedRepairStatus;
  repairRequesting: boolean;
  repairMessage?: string;
};

const runtimeTaskIds = new Set(RUNTIME_TASKS.map((task) => task.id));

let stackName = $state("");
let stackId = $state("");
let jobId = $state("");
let applianceReceipt = $state<WizardApplianceReceipt>();
let creationOperation = $state<CreationOperation>("stack");
let registrationToken = $state("");
let stackKitHandoff = $state<StackKitIdentityHandoff | null>(null);
let lease = $state<LeaseSummary | null>(null);
// A Modern Homelab rollout: its running phase and, when it stopped, its
// closed reason with the names of the servers that reason names.
let modernRollout = $state<ModernRollout | null>(null);
let modernLinkFailure = $state<ModernLinkFailure | null>(null);
let modernServerNames = $state<Record<string, string>>({});
let modernFailureSentence = $derived.by(() => {
  if (!modernLinkFailure) return "";
  const ids = modernFailureServerIds(modernLinkFailure, modernRollout);
  const names = ids.map((id) => modernServerNames[id] ?? "");
  if (names.length === 0 || names.some((name) => !name)) return "";
  return modernFailureText(modernLinkFailure, names);
});
// What is left after a verified Modern rollout, and the kit's own name for
// its install step.
let modernResult = $derived(modernOutcome(modernRollout));
let groupLabels = $derived<Partial<Record<string, string>>>(
  modernRollout ? { rollout: modernInstallLabel(modernRollout) } : {},
);
let runtimePhase = $state("");
let pendingHomeAddressServerId = $state("");
let pendingHomeAddressEmail = $state("");
let pendingHomeAddressConfirmed = $state(false);
let pendingHomeAddressError = $state("");
let switchingPendingHomeOnly = $state(false);
let awaitingHomeAddress = $derived(
  runtimePhase === "awaiting_home_address" &&
    Boolean(pendingHomeAddressServerId) &&
    !pendingHomeAddressConfirmed,
);
let verificationStatus = $state("");
let runtimeProof = $state<Record<string, RuntimeProofEntry>>({});
let simulationPreviewStatus = $state("");
let simulationPreviewUrl = $state("");
let simulationPreviewExpiresAt = $state("");
let e2eProof = $state<Record<string, unknown> | null>(null);
let tasks = $state<Task[]>(createTaskList());
let latestJobMessage = $state("");
let jobState = $state("");
let jobWaitReason = $state("");
let jobNextResumeAt = $state("");
let jobResumeAvailableAt = $state("");
let jobResumeAvailable = $state(false);
let pollingInterval: ReturnType<typeof setInterval> | null = null;
let requirements = $state<DeploymentRequirements | null>(null);
let serverProvisioningMode = $state<ServerProvisioningMode | "legacy">(
  "legacy",
);
let remoteServerHost = $state("");
let remoteServerUser = $state("");
let remoteServerPort = $state<number | null>(null);
let serverUrl = $state("");
let registryConnectCommand = $state("");
// The private-LAN bridge pin applies only while serverUrl is that bridge.
let lanBridge = $state<{ url: string; pin: string } | null>(null);
let lanPin = $derived(lanBridge && lanBridge.url === serverUrl ? lanBridge.pin : "");
// The Guard binary pin set the install command carries; empty until the
// control plane names a trusted digest, and no command is shown without it.
let binaryPin = $state("");
let copiedCommand = $state<string | null>(null);
let copiedErrorDetails = $state(false);
let showAllCommands = $state(false);
let showInstallCommand = $derived(
  serverProvisioningMode === "install-command" ||
    serverProvisioningMode === "legacy",
);
let oneLinerPreviewRequired = $derived(
  serverProvisioningMode === "install-command",
);
let backendCompleted = $state(false);
let jobType = $state("");
// A completed rollout whose core applied while an independent component could
// not be finished. It is a completion with attention, never a failure.
let degradedCompletion = $state<DegradedCompletion | null>(null);
let operationRefs = $state<OperationReferences>({ reasonCodes: [] });
let repairTrackers = $state<Record<string, RepairTracker>>({});
const REPAIR_POLL_INTERVAL = 5_000;
const repairPollTimers = new Map<string, ReturnType<typeof setTimeout>>();
let waitingForProviderProvision = $derived(
  jobState === "waiting" && jobWaitReason === "waiting_provider_provision",
);
let waitingForManagedRuntime = $derived(
  jobState === "waiting" &&
    (jobWaitReason === "waiting_enrollment" ||
      jobWaitReason === "waiting_canonical_guard" ||
      waitingForProviderProvision),
);
let nextResumeLabel = $derived(formatNextResumeAt(jobNextResumeAt));
let resumeAvailableLabel = $derived(formatNextResumeAt(jobResumeAvailableAt));
let pairingTokenExpiresAt = $state("");
let pairingStartedAt = $state("");
let expectedDeviceName = $state("");
let plannedServerId = $state("");
let guardConnectionWaitStartedAt = $state(0);
let existingServerIds = new Set<string>();
let existingServerBaselineKnown = false;
let connectedServer = $state<CanonicalServer | null>(null);
let connectionPollError = $state("");
let connectionPollingInProgress = false;
let connectionPollingInterval: ReturnType<typeof setInterval> | null = null;
let remoteEnrollmentPollingInterval: ReturnType<typeof setInterval> | null =
  null;
let connectionClock = $state(Date.now());
const CONNECTION_POLL_INTERVAL = 3000;
const GUARD_HEARTBEAT_FRESH_MS = 90_000;
const GUARD_HEARTBEAT_FUTURE_SKEW_MS = 30_000;
const CONNECT_REMOTE_GUARD_WAIT_MS = 5 * 60_000;
let agentPairingRequired = $derived(
  requiresGuardConnection(creationOperation, serverProvisioningMode),
);
let agentPairingWaiting = $derived(
  agentPairingRequired && backendCompleted && !connectedServer,
);
let pairingJobId = $state("");
let remoteEnrollmentState = $state("");
let remoteEnrollmentFailed = $state(false);
let remoteEnrollmentActive = $derived(
  serverProvisioningMode === "connect-remote" &&
    agentPairingRequired &&
    !connectedServer &&
    Boolean(pairingJobId) &&
    !remoteEnrollmentFailed &&
    remoteEnrollmentState !== "completed" &&
    remoteEnrollmentState !== "success" &&
    remoteEnrollmentState !== "failed" &&
    remoteEnrollmentState !== "error",
);
let remoteEnrollmentSucceeded = $derived(
  remoteEnrollmentState === "completed" || remoteEnrollmentState === "success",
);
// Homelab connects to the person's server itself: no command to run anywhere.
let connectsOverSsh = $derived(serverProvisioningMode === "connect-remote");
// Why the connection failed, when the job names a reason the page can act on.
let homelabUnreachable = $state(false);
let sshSignInRejected = $state(false);
// The reason of a failed SSH connection in the person's language. A reason
// this page does not know keeps the job's own words.
function remoteEnrollmentFailureText(job: {
  error?: string;
  message?: string;
}): string {
  const raw = [job.error, job.message].filter(Boolean).join("\n");
  homelabUnreachable = raw.includes("remote_ssh_homelab_unreachable");
  sshSignInRejected =
    /remote_ssh_(auth_failed|sudo_refused)|unable to authenticate/.test(raw);
  if (homelabUnreachable) return tr("connect.reach.title");
  if (sshSignInRejected || /remote_ssh_(not_ready|host_key_changed)/.test(raw)) {
    const known = getTroubleshootingForError(raw);
    return `${known.message}. ${known.details} ${known.steps.join(" ")}`;
  }
  return sanitizeSensitiveText(
    raw || tr("ui.stacksCreatingCreation-controller.remoteSSHEnrollmentFailed"),
  );
}
let pairingTokenExpired = $derived(
  Boolean(pairingTokenExpiresAt) &&
    Date.parse(pairingTokenExpiresAt) <= connectionClock,
);
// The wizard seeded a Pocket ID owner (local or cloud-linked custom
// bootstrap). Rollouts for such stacks must return the identity handoff.
let ownerSeedExpected = $state(false);
let ownerSeedSummary = $state<{
  email?: string;
  username?: string;
  displayName?: string;
  source?: string;
} | null>(null);
let pollErrorCount = $state(0);
// A poll the browser could not complete (network, gateway token, expired
// session) says nothing about the job: it is shown as a banner and polling
// continues, the task list stays as the backend last reported it.
let connectionIssue = $state<"" | "offline" | "auth">("");
const MAX_POLL_ERRORS = 5;
const BASE_POLL_INTERVAL = 3000;
// Transient poll failures back off up to a minute instead of stopping the
// loop: the page stays resumable and a recovery on the backend is observed.
const MAX_POLL_BACKOFF_MS = 60_000;
let nextPollAttemptAt = 0;
// A dropped SSE stream is re-armed with bounded backoff; polling keeps the
// page current while the stream is down.
const SSE_RETRY_BASE_MS = 5_000;
const SSE_RETRY_MAX_MS = 60_000;
let streamRetryAttempt = 0;
let streamRetryTimer: ReturnType<typeof setTimeout> | null = null;
// While the SSE stream delivers change notifications, polling drops to a
// slow safety net; a stream failure restores the fast interval.
const SSE_SAFETY_POLL_INTERVAL = 15_000;
// Job IDs are durable references; issued credentials stay in component memory.
let pairingTokenIssued = false;
let pairingRecoveryBusy = $state(false);
let pairingRecoveryError = $state("");
let remoteEnrollmentMessage = $state("");
let remoteEnrollmentStep = $state("");
// The job reports its steps in English for the log; the page names them itself.
let remoteEnrollmentStepText = $derived(
  remoteEnrollmentStep === "remote_ssh_install"
    ? tr("ui.stacksCreatingCreationRunStatus.sshInstalling")
    : remoteEnrollmentStep === "remote_ssh_await_registration" ||
        remoteEnrollmentStep === "remote_ssh_enrolled"
      ? tr("ui.stacksCreatingCreationRunStatus.sshWaiting")
      : tr("ui.stacksCreatingCreationRunStatus.connectingToYourNodeOver"),
);
let remoteEnrollmentProgress = $state(0);
let jobStreamClose: (() => void) | null = null;
let sseActive = false;
let pageDestroyed = false;
let pollingInProgress = $state(false);
let waitingRecoveryAvailable = $derived(
  waitingForManagedRuntime && jobResumeAvailable,
);
let retryingRollout = $state(false);
let retryError = $state("");
let jobRetryable = $state<boolean | undefined>(undefined);
// Ticks once per second so the phase timers and the time-weighted progress
// bar keep moving between backend updates.
let progressClock = $state(Date.now());
let progressClockTimer: ReturnType<typeof setInterval> | null = null;
let taskTimelineMemo: TaskTimeline = {};
// Phase timers survive a reload of this tab: the observed times are kept per
// job in sessionStorage.
const TASK_TIMELINE_STORAGE_PREFIX = "homelab.creation.timeline.";

function restoreTaskTimeline() {
  if (Object.keys(taskTimelineMemo).length > 0) return;
  try {
    const stored = sessionStorage.getItem(TASK_TIMELINE_STORAGE_PREFIX + jobId);
    const parsed: unknown = stored ? JSON.parse(stored) : null;
    if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) {
      taskTimelineMemo = parsed as TaskTimeline;
    }
  } catch {
    // Storage unavailable or corrupt: timers start from this observation.
  }
}

function persistTaskTimeline() {
  try {
    sessionStorage.setItem(
      TASK_TIMELINE_STORAGE_PREFIX + jobId,
      JSON.stringify(taskTimeline),
    );
  } catch {
    // Storage unavailable: timers fall back to this tab's memory.
  }
}
let taskTimeline = $derived.by(() => {
  taskTimelineMemo = stampTaskTimeline(tasks, taskTimelineMemo, Date.now());
  return taskTimelineMemo;
});
// Where the apply stands among its runtime owners, as the pinned StackKits CLI
// reports them on the job's live log. It belongs to one job: a retry or a
// replacement job starts without it, and a StackKits release that reports no
// owners leaves the time-based pacing in place.
let reportedOwnerProgress = $state<{
  jobId: string;
  progress: OwnerProgress;
} | null>(null);
let ownerProgress = $derived(
  reportedOwnerProgress?.jobId === jobId
    ? reportedOwnerProgress.progress
    : null,
);
let ownerProgressRefreshing = false;
// An owner reports every 15 seconds; the newest records of the job hold it.
const OWNER_PROGRESS_LOG_WINDOW = 200;

async function refreshOwnerProgress(forJobId: string) {
  const applying = tasks.some(
    (task) => task.id === "stackkit_rollout" && task.status === "running",
  );
  if (!applying || ownerProgressRefreshing) return;
  ownerProgressRefreshing = true;
  try {
    const progress = latestOwnerProgress(
      await getRuntimeLogs({ jobId: forJobId }, OWNER_PROGRESS_LOG_WINDOW),
    );
    if (forJobId !== jobId || pageDestroyed || !progress) return;
    // Owner pacing continues from the share the time-paced bar had reached when
    // the owners first reported for this job.
    const floor =
      reportedOwnerProgress?.jobId === forJobId
        ? reportedOwnerProgress.progress.floor
        : rolloutPaceShare(tasks, taskTimeline, Date.now());
    reportedOwnerProgress = {
      jobId: forJobId,
      progress: { ...progress, floor },
    };
    tasks = withOwnerProgress(tasks, progress);
  } catch {
    // Owner progress is an addition to the job state: without it the page
    // keeps its time-based pacing.
  } finally {
    ownerProgressRefreshing = false;
  }
}
// Once owner pacing is in use the bar only moves forward within the job.
let shownProgress: { jobId: string; value: number } | null = null;
let taskProgress = $derived.by(() => {
  const computed = computeOverallProgress(
    tasks,
    taskTimeline,
    progressClock,
    ownerProgress,
  );
  if (!ownerProgress) return computed;
  const held = shownProgress?.jobId === jobId ? shownProgress.value : 0;
  shownProgress = { jobId, value: Math.max(held, computed) };
  return shownProgress.value;
});
let overallProgress = $derived(
  agentPairingRequired
    ? Math.round(
        (taskProgress * tasks.length + (connectedServer ? 100 : 0)) /
          (tasks.length + 1),
      )
    : taskProgress,
);
// The failed step of a Modern rollout names its error and first step.
let shownTasks = $derived(
  withModernFailure(tasks, modernFailureHelp(modernLinkFailure)),
);
let groupStatuses = $derived(computeGroupStatuses(shownTasks, groupLabels));
let currentPhaseIndex = $derived(
  groupStatuses.findIndex((gs) => gs.status !== "completed"),
);
let currentPhase = $derived(
  currentPhaseIndex >= 0 ? groupStatuses[currentPhaseIndex] : undefined,
);
// The account and the address a person needs to sign in. Recovery is set up
// afterwards in the sign-in section, so its absence is not a missing hand-off.
let hasStackKitSignIn = $derived(
  Boolean(stackKitHandoff?.ownerUsername && stackKitHandoff?.loginGatewayUrl),
);
let hasStackKitIdentityHandoff = $derived(
  hasStackKitSignIn &&
    Boolean(
      stackKitHandoff?.recoveryRefPresent || stackKitHandoff?.recoveryHashPresent,
    ),
);
let hasVerifiedRuntimeProof = $derived(
  runtimePhase === "verified" &&
    verificationStatus === "verified" &&
    Boolean(e2eProof),
);
// A create/provision job can finish before a StackKit rollout has begun.
let rolloutJobDetected = $derived(
  jobType === "deploy" ||
    runtimePhase === "deployed" ||
    runtimePhase === "verified",
);
// The finished job was the setup of the homelab itself, on whichever server:
// nothing is left to review or to start.
let homelabInstalled = $derived(
  backendCompleted &&
    creationOperation === "stack" &&
    rolloutJobDetected &&
    !degradedCompletion,
);
// Installation and identity activation are separate real outcomes. The
// completion screen reads the current identity status from its owner API;
// legacy metadata is not a substitute for an enrolled passkey.
let handoffMissingFailure = $derived(
  backendCompleted &&
    creationOperation === "stack" &&
    serverProvisioningMode === "kombify-cloud" &&
    !hasVerifiedRuntimeProof &&
    !degradedCompletion,
);
let degradedComponents = $derived<DegradedComponentView[]>(
  (degradedCompletion?.components ?? []).map((component) => {
    const tracker = repairTrackers[component.component];
    const tracked =
      tracker && tracker.status !== "requesting" && tracker.status !== "denied"
        ? tracker.status
        : undefined;
    return {
      ...component,
      repairStatus: effectiveRepairStatus(component, tracked),
      repairRequesting: tracker?.status === "requesting",
      repairMessage: tracker?.message,
    };
  }),
);
let isComplete = $derived(
  backendCompleted &&
    tasks.every((t) => t.status === "completed") &&
    !handoffMissingFailure &&
    (!agentPairingRequired || Boolean(connectedServer)),
);
let failedTask = $derived(shownTasks.find((t) => t.status === "failed"));
let hasFailed = $derived(
  tasks.some((t) => t.status === "failed") || handoffMissingFailure,
);
let failedTaskId = $derived(failedTask?.id || "");
let hasManagedLeaseReference = $derived(Boolean(lease?.id));
let creationHeaderLabel = $derived(
  creationOperation === "add-server"
    ? tr("ui.stacksCreatingCreation-controller.additionalNode")
    : creationOperation === "add-use-case"
      ? tr("layout.addUseCases.title")
      : stackName ||
        tr("ui.stacksCreatingCreation-controller.creatingStackKitDeployment"),
);
let postLeaseManagedCloudFailure = $derived(
  creationOperation === "stack" &&
    serverProvisioningMode === "kombify-cloud" &&
    Boolean(stackId) &&
    hasManagedLeaseReference &&
    isPostLeaseRuntimeTask(failedTaskId),
);
let stackKitArtifactOrRoutingFailure = $derived(
  postLeaseManagedCloudFailure && isStackKitArtifactOrRoutingTask(failedTaskId),
);
let modernRolloutRetry = $derived(
  Boolean(modernRollout || modernLinkFailure),
);
let failureRetryDispatch = $derived(
  retryDispatchFor(
    {
      job_id: jobId,
      type: jobType,
      lease_id: lease?.id,
      retryable: jobRetryable,
    },
    { modern: modernRolloutRetry },
  ),
);
let connectRemoteConnectionReady = $derived(
  serverProvisioningMode === "connect-remote" &&
    (Boolean(connectedServer) || remoteEnrollmentSucceeded),
);
let connectRemoteStackKitFailed = $derived(
  serverProvisioningMode === "connect-remote" &&
    hasFailed &&
    connectRemoteConnectionReady &&
    !remoteEnrollmentFailed,
);
let failurePrimaryActionLabel = $derived(
  retryingRollout
    ? tr("ui.stacksCreatingCreation-controller.retrying")
    : connectRemoteStackKitFailed && failureRetryDispatch
        ? failureRetryDispatch.kind === "rollout"
          ? tr(
              "ui.stacksCreatingCreation-controller.continueStackKitRolloutOnConnected",
            )
          : failureRetryDispatch.kind === "deploy"
            ? tr(
                "ui.stacksCreatingCreation-controller.continueStackKitDeploymentOnConnected",
              )
            : tr(
                "ui.stacksCreatingCreation-controller.continueStackKitOnConnectedNode",
              )
        : failureRetryDispatch?.kind === "rollout"
          ? tr("ui.stacksCreatingCreation-controller.retryRollout")
          : failureRetryDispatch?.kind === "deploy"
            ? tr("ui.stacksCreatingCreation-controller.retryDeployment")
            : failureRetryDispatch?.kind === "provision"
              ? tr("ui.stacksCreatingCreation-controller.retryServerRequest")
              : tr("ui.login.tryAgain"),
);
let failurePrimaryActionDisabled = $derived(retryingRollout);
let failurePrimaryActionAvailable = $derived(jobRetryable !== false);
// A verified Modern rollout says what is really left: the passkey at home,
// or nothing.
let modernCompletionTitle = $derived(
  modernResult === "passkey"
    ? tr("stack.link.done.passkeyTitle")
    : modernResult === "done"
      ? tr("creation.next.openHeadline")
      : "",
);
let modernCompletionSubtitle = $derived(
  modernResult === "passkey"
    ? tr("stack.link.done.passkeyStatus")
    : modernResult === "done"
      ? tr("stack.link.done.status")
      : "",
);
let kitCompletionTitle = $derived(
  degradedCompletion
    ? degradedCompletion.components.length > 1
      ? tr("ui.stacksCreatingCreationDegraded.titleMany", {
          count: degradedCompletion.components.length,
        })
      : tr("ui.stacksCreatingCreationDegraded.titleOne")
    : creationOperation === "add-server"
      ? agentPairingRequired
        ? tr("ui.stacksCreatingCreation-controller.nodeConnected")
        : serverProvisioningMode === "kombify-cloud"
          ? tr("ui.stacksCreatingCreationLease.managedNodeRequested")
          : tr("ui.stacksCreatingCreation-controller.nodeRegistrationReady")
      : serverProvisioningMode === "hypervisor"
        ? tr("wizard.server.hypervisor.connected")
        : serverProvisioningMode === "kombify-cloud" || homelabInstalled
          ? tr("wizard.identity.installationComplete")
          : serverProvisioningMode === "connect-remote"
            ? tr("ui.stacksCreatingCreation-controller.configurationPrepared")
            : tr("ui.stacksCreatingCreation-controller.nodeConnectionReady"),
);
let kitCompletionSubtitle = $derived(
  degradedCompletion
    ? tr("ui.stacksCreatingCreationDegraded.subtitle")
    : creationOperation === "add-server"
      ? agentPairingRequired
        ? tr(
            "ui.stacksCreatingCreation-controller.reportedAFreshGuardHeartbeat",
            {
              name:
                connectedServer?.name ||
                tr("ui.creationController.theAdditionalNode"),
            },
          )
        : serverProvisioningMode === "kombify-cloud"
          ? tr(
              "ui.stacksCreatingCreation-controller.kombifyRequestedTheAdditionalManaged",
            )
          : tr(
              "ui.stacksCreatingCreation-controller.theAdditionalNodeRegistrationIs",
            )
      : serverProvisioningMode === "kombify-cloud"
        ? tr("wizard.identity.installationDescription")
        : homelabInstalled
          ? tr("creation.next.installedStatus")
          : serverProvisioningMode === "connect-remote"
            ? tr(
                "ui.stacksCreatingCreation-controller.yourRemoteNodeConfigurationIs",
              )
            : serverProvisioningMode === "hypervisor"
              ? tr("wizard.server.hypervisor.connectedDetail")
              : tr(
                  "ui.stacksCreatingCreation-controller.connectYourNodeToContinue",
                ),
);
// A degraded completion keeps its own guidance: a component that did not
// finish is something left to do.
let completionTitle = $derived(
  degradedCompletion
    ? kitCompletionTitle
    : modernCompletionTitle || kitCompletionTitle,
);
let completionSubtitle = $derived(
  degradedCompletion
    ? kitCompletionSubtitle
    : modernCompletionSubtitle || kitCompletionSubtitle,
);
let dashboardHref = $derived(() => {
  const params = homelabInstalled ? [] : ["phase=review"];
  if (stackId) params.unshift(`stack=${encodeURIComponent(stackId)}`);
  return `/dashboard?${params.join("&")}`;
});
let monitoringHref = $derived(() => {
  const params = ["focus=servers"];
  if (stackId) params.unshift(`stack_id=${encodeURIComponent(stackId)}`);
  return `/monitoring?${params.join("&")}`;
});
let servicesHref = $derived(() => {
  return stackId
    ? `/services?kit_deployment_id=${encodeURIComponent(stackId)}`
    : "/services";
});
let proofRows = $derived(
  ([
    ["simulation", tr("ui.stacksCreatingCreation-controller.simulationGate")],
    ["rollout", tr("ui.stacksCreatingCreation-controller.stackkitRollout")],
    [
      "verification",
      tr("ui.stacksCreatingCreation-controller.serviceVerification"),
    ],
    ["restore", tr("ui.stacksCreatingCreation-controller.restoreDrill")],
  ] as const)
    .map(([key, label]) => ({
      key,
      label,
      status: runtimeProof[key]?.status || "missing",
      action: runtimeProof[key]?.action,
    }))
    .filter((row) => row.status !== "missing" || backendCompleted),
);
// Current step info for the active phase of the progress reel
let currentTask = $derived(
  tasks.find((t) => t.status === "running") ??
    tasks.find((t) => t.status === "pending"),
);
let currentStepInfo = $derived(
  currentTask ? STEP_DETAILS[currentTask.id] : null,
);
let currentStepMessage = $derived(
  currentTask?.message || latestJobMessage || "",
);

// If we can't derive a job id, the page must not pretend success.
let initError = $state<string | null>(null);
const capturedCreationFailureJobIds = new Set<string>();
const capturedRolloutResultKeys = new Set<string>();

function ensureRuntimeTaskList() {
  if (creationOperation === "add-server") {
    replaceTaskListIfShapeChanged(
      createAddServerTaskList(serverProvisioningMode),
    );
    return;
  }
  const hasRuntimeTasks = tasks.some((task) => runtimeTaskIds.has(task.id));
  if (!hasRuntimeTasks) {
    tasks = createRuntimeTaskList();
  }
}

function replaceTaskListIfShapeChanged(next: Task[]) {
  const currentIds = tasks.map((task) => task.id).join("|");
  const nextIds = next.map((task) => task.id).join("|");
  if (currentIds !== nextIds) {
    tasks = next;
  }
}

function syncTaskListForOperation() {
  if (creationOperation === "add-server") {
    replaceTaskListIfShapeChanged(
      createAddServerTaskList(serverProvisioningMode),
    );
    return;
  }
  if (serverProvisioningMode === "kombify-cloud") {
    ensureRuntimeTaskList();
  }
}

// Pairing authority stays in Homelab; the command never contains the capability.
// The server of a new Homelab has nothing of kombify yet, in kombify Cloud too:
// `stackkit connect` is no command there. The installer brings what it needs.
let installerConnects = $derived(
  Boolean(lanPin) || Boolean(registryConnectCommand),
);
let installCommand = $derived(
  installerConnects
    ? generateInstallerConnectCommand(serverUrl, lanPin, binaryPin)
    : registryConnectCommand,
);
let connectAddressMissing = $state(false);

async function loadConnectCommand() {
  registryConnectCommand = "";
  connectAddressMissing = false;
  const registry = await getWorkerRegistryUrl();
  connectAddressMissing = registry.address_missing === true;
  serverUrl = registry.url;
  registryConnectCommand = registry.connect_command;
  lanBridge = registry.lan_pin ? { url: registry.url, pin: registry.lan_pin } : null;
}

// The command the person runs on their own server is the next step of a
// finished creation: shown once there is one and no Guard pairing replaces it.
let installCommandVisible = $derived(
  showInstallCommand &&
    Boolean(registrationToken) &&
    !agentPairingRequired,
);

function applyJoinServerBaseline(existingServerIdsValue: unknown) {
  const baseline = restoreJoinServerBaseline(existingServerIdsValue);
  if (!baseline.known) return;
  existingServerBaselineKnown = true;
  existingServerIds = baseline.ids;
}

function applyPlannedServerTarget(source: Record<string, unknown>) {
  const next = resolvePlannedServerTarget(source);
  if (next) plannedServerId = next;
}

function usesAuthoritativeConnectRemoteTarget(): boolean {
  return (
    serverProvisioningMode === "connect-remote" &&
    Boolean(plannedServerId.trim())
  );
}

function guardHeartbeatFreshness() {
  return {
    connectionClock,
    freshMs: GUARD_HEARTBEAT_FRESH_MS,
    futureSkewMs: GUARD_HEARTBEAT_FUTURE_SKEW_MS,
    pairingStartedAt,
  };
}

function hasFreshGuardHeartbeat(server: CanonicalServer): boolean {
  return serverHasFreshGuardHeartbeat(
    server,
    stackId,
    guardHeartbeatFreshness(),
  );
}

function selectConnectedServer(
  servers: CanonicalServer[],
): CanonicalServer | null {
  return selectGuardConnectedServer({
    servers,
    stackId,
    creationOperation,
    existingServerBaselineKnown,
    existingServerIds,
    expectedDeviceName,
    remoteServerHost,
    ...guardHeartbeatFreshness(),
  });
}

function stopRemoteEnrollmentPolling() {
  if (remoteEnrollmentPollingInterval) {
    clearInterval(remoteEnrollmentPollingInterval);
    remoteEnrollmentPollingInterval = null;
  }
}

function stopConnectionPolling() {
  if (connectionPollingInterval) {
    clearInterval(connectionPollingInterval);
    connectionPollingInterval = null;
  }
}

function expireConnectedServerWithoutFreshHeartbeat() {
  if (!connectedServer || hasFreshGuardHeartbeat(connectedServer)) return;
  connectedServer = null;
  connectionPollError = tr(
    "ui.stacksCreatingCreation-controller.thePreviouslyVerifiedGuardHeartbeat",
  );
}

function maybeExpireConnectRemoteGuardWait() {
  if (
    !usesAuthoritativeConnectRemoteTarget() ||
    !remoteEnrollmentSucceeded ||
    connectedServer ||
    !guardConnectionWaitStartedAt
  ) {
    return;
  }
  if (
    Date.now() - guardConnectionWaitStartedAt <
    CONNECT_REMOTE_GUARD_WAIT_MS
  ) {
    return;
  }
  connectionPollError = tr(
    "ui.stacksCreatingCreation-controller.guardHasNotReportedA",
  );
}

function guardConnectionPollingReady(): boolean {
  if (backendCompleted) return true;
  return (
    serverProvisioningMode === "connect-remote" && remoteEnrollmentSucceeded
  );
}

async function pollAuthoritativeConnectRemoteServer() {
  const server = await getCanonicalServer(plannedServerId);
  connectionPollError = "";
  if (
    authoritativeConnectRemoteReady(
      server,
      plannedServerId,
      stackId,
      guardHeartbeatFreshness(),
    )
  ) {
    connectedServer = server;
    registrationToken = "";
    return;
  }
  if (connectedServer) {
    expireConnectedServerWithoutFreshHeartbeat();
  }
  maybeExpireConnectRemoteGuardWait();
}

async function pollGuardConnection() {
  // Advance and apply the local heartbeat TTL even while an earlier registry
  // request is still in flight. A hung or failing projection must never keep
  // a cached connection claim alive beyond the canonical freshness window.
  connectionClock = Date.now();
  expireConnectedServerWithoutFreshHeartbeat();
  if (
    !agentPairingRequired ||
    !guardConnectionPollingReady() ||
    !stackId ||
    connectionPollingInProgress
  ) {
    return;
  }
  connectionPollingInProgress = true;
  try {
    if (usesAuthoritativeConnectRemoteTarget()) {
      await pollAuthoritativeConnectRemoteServer();
      return;
    }
    const servers = await listCanonicalServers(stackId || undefined);
    connectionPollError = "";
    const nextConnectedServer = selectConnectedServer(servers);
    if (nextConnectedServer) {
      connectedServer = nextConnectedServer;
      registrationToken = "";
    } else if (connectedServer) {
      expireConnectedServerWithoutFreshHeartbeat();
    }
  } catch {
    connectionPollError = usesAuthoritativeConnectRemoteTarget()
      ? tr("ui.stacksCreatingCreation-controller.theReservedNodeCouldNot")
      : tr("ui.stacksCreatingCreation-controller.theNodeProjectionCouldNot");
  } finally {
    connectionPollingInProgress = false;
  }
}

function startConnectionPolling() {
  if (
    !agentPairingRequired ||
    !guardConnectionPollingReady() ||
    connectionPollingInterval
  ) {
    return;
  }
  void pollGuardConnection();
  connectionPollingInterval = setInterval(
    pollGuardConnection,
    CONNECTION_POLL_INTERVAL,
  );
}

function startRemoteEnrollmentPolling() {
  if (
    serverProvisioningMode !== "connect-remote" ||
    !pairingJobId ||
    remoteEnrollmentSucceeded ||
    remoteEnrollmentFailed ||
    remoteEnrollmentPollingInterval
  ) {
    return;
  }
  void pollRemoteEnrollmentJob();
  remoteEnrollmentPollingInterval = setInterval(
    pollRemoteEnrollmentJob,
    CONNECTION_POLL_INTERVAL,
  );
}

// Poll job status from API with exponential backoff on errors
async function pollJobStatus() {
  if (!jobId || pollingInProgress) return;
  if (Date.now() < nextPollAttemptAt) return;
  pollingInProgress = true;
  connectionClock = Date.now();

  const polledJobId = jobId;
  try {
    const job = await getJob(polledJobId);
    // The page switched to another job (retry, resume, replacement) while
    // this request was in flight: its answer belongs to the old job.
    if (polledJobId !== jobId || pageDestroyed) return;
    pollErrorCount = 0; // Reset on success
    nextPollAttemptAt = 0;
    connectionIssue = "";

    const replacementJobId = job?.superseded_by_job_id?.trim() || "";
    if (replacementJobId && replacementJobId !== polledJobId) {
      await followReplacementJob(replacementJobId);
      return;
    }

    if (job) {
      jobType = job.type || jobType;
      const jobStatus = job.state || "pending";
      jobState = jobStatus;
      jobRetryable = job.retryable;
      jobWaitReason = job.wait_reason?.trim() || "";
      jobNextResumeAt = job.next_resume_at?.trim() || "";
      jobResumeAvailableAt = job.resume_available_at?.trim() || "";
      jobResumeAvailable = job.resume_available === true;
      const nextJobMessage =
        job.message ||
        (tasks.some((task) => task.id === job.current_step)
          ? ""
          : job.current_step) ||
        "";
      latestJobMessage = nextJobMessage || latestJobMessage || "";
      const result = normalizeJobResult(job.result);
      if (result) {
        applyJobResult(result);
      }
      operationRefs = extractOperationReferences(job, result);
      syncTaskListForOperation();
      if (
        creationOperation !== "add-server" &&
        typeof job.step === "string" &&
        runtimeTaskIds.has(job.step)
      ) {
        ensureRuntimeTaskList();
      }

      // Handle failed jobs with detailed error info
      if (jobStatus === "failed" || jobStatus === "error") {
        const legacyCurrentStep = (job as any)?.current_step as
          string | undefined;
        const legacyErrorMessage = (job as any)?.error_message as
          string | undefined;
        const failureError =
          job.error || job.message || legacyErrorMessage || legacyCurrentStep;
        const backendDetails =
          job.error_details ||
          (job.result as any)?.error_details ||
          legacyErrorMessage;
        const failureDetails = buildFailureDetails(
          job,
          result,
          buildFailureFallback(failureError, backendDetails),
          stackId,
        );

        captureCreationFailure(job, failureError, failureDetails);

        tasks = updateTasksWithError(tasks, {
          step: job.step,
          error: failureError,
          error_details: failureDetails,
          state: job.state,
          user_guidance: job.user_guidance,
        });
        stopPolling();
        return;
      }

      // Reflect the backend's reported step transitions on the visible task
      // list - never fabricate progress past what the backend has emitted.
      tasks = withOwnerProgress(
        withModernPhase(updateTasksFromJob(tasks, job), modernRollout),
        ownerProgress,
      );
      persistTaskTimeline();
      void refreshOwnerProgress(polledJobId);

      await pollRemoteEnrollmentJob();

      if (jobStatus === "completed" || jobStatus === "success") {
        backendCompleted = true;
        const resultRecord = result || {};
        const verifiedRuntime = hasVerifiedRuntimeResult(resultRecord);
        const identityHandoff = extractStackKitIdentityHandoff(resultRecord);
        degradedCompletion = extractDegradedCompletion(jobStatus, result);
        if (degradedCompletion) {
          tasks = markDegradedTasks(tasks, degradedCompletion);
          trackAutomaticRepairs(degradedCompletion);
        }
        const missingCloudHandoff =
          creationOperation === "stack" &&
          serverProvisioningMode === "kombify-cloud" &&
          !verifiedRuntime &&
          !degradedCompletion;
        if (missingCloudHandoff) {
          tasks = updateTasksWithError(tasks, {
            step: "verify_rollout",
            error: tr(
              "ui.stacksCreatingCreation-controller.stackkitRuntimeVerificationMissing",
            ),
            error_details: tr(
              "ui.stacksCreatingCreation-controller.theCompletedRuntimeJobDid",
            ),
          });
          captureRolloutResultOnce(
            "homelab:rollout_failed",
            rolloutAnalyticsInput({
              jobId: (job as { id?: string }).id ?? jobId,
              stackId,
              runtimePhase:
                getString(resultRecord, ["runtime_phase"]) || runtimePhase,
              verificationStatus:
                getString(resultRecord, ["verification_status"]) ||
                verificationStatus,
              errorCode: "runtime_verification_missing",
              identityHandoffPresent: false,
            }),
          );
          stopPolling();
        } else {
          captureRolloutResultOnce(
            "homelab:rollout_completed",
            rolloutAnalyticsInput({
              jobId: (job as { id?: string }).id ?? jobId,
              stackId,
              runtimePhase:
                getString(resultRecord, ["runtime_phase"]) || runtimePhase,
              verificationStatus:
                getString(resultRecord, ["verification_status"]) ||
                verificationStatus,
              proofKeyCount: Object.keys(
                asRecord(resultRecord.runtime_proof) ?? runtimeProof,
              ).length,
              identityHandoffPresent: Boolean(identityHandoff),
            }),
          );
        }
        stopPolling();
        startConnectionPolling();
        startRemoteEnrollmentPolling();
        if (serverProvisioningMode !== "connect-remote") {
          ensurePairingCommandPrepared();
        }
        return;
      }

      // A canceled job must not leave the page in an endless spinner: surface
      // it as a failure with the normal retry path.
      if (job.state === "canceled") {
        tasks = updateTasksWithError(tasks, {
          step: job.step || tasks[0]?.id,
          error: tr("ui.stacksCreatingCreation-controller.jobWasCanceled"),
          error_details: tr(
            "ui.stacksCreatingCreation-controller.theBackendCanceledThisJob",
          ),
          state: job.state,
          user_guidance: job.user_guidance,
        });
        stopPolling();
        return;
      }
    }
  } catch (e) {
    console.error("Failed to poll job status:", e);

    if (polledJobId !== jobId || pageDestroyed) return;

    // Session expiry is not a network problem: say so instead of telling the
    // user to check their connection. A failed gateway token fetch is a
    // transient 401 the client creates itself and counts as a network blip.
    const authFailure =
      e instanceof ApiRequestError &&
      (e.status === 401 || e.status === 403) &&
      e.code !== "gateway_auth_unavailable";
    if (authFailure) connectionIssue = "auth";

    pollErrorCount += 1;
    // Keep trying with bounded exponential backoff; only tell the user after
    // repeated failures, and keep the background retries running.
    nextPollAttemptAt =
      Date.now() +
      Math.min(
        BASE_POLL_INTERVAL * 2 ** (pollErrorCount - 1),
        MAX_POLL_BACKOFF_MS,
      );
    if (!authFailure && pollErrorCount >= MAX_POLL_ERRORS) {
      connectionIssue = "offline";
    }
  } finally {
    // A switch to another job already restarted tracking for that job.
    if (polledJobId === jobId) pollingInProgress = false;
  }
}

function stopPolling() {
  if (pollingInterval) {
    clearInterval(pollingInterval);
    pollingInterval = null;
  }
  if (jobStreamClose) {
    jobStreamClose();
    jobStreamClose = null;
  }
  if (streamRetryTimer) {
    clearTimeout(streamRetryTimer);
    streamRetryTimer = null;
  }
  streamRetryAttempt = 0;
  nextPollAttemptAt = 0;
  startRemoteEnrollmentPolling();
}

function restoreFastPolling() {
  if (!sseActive) return;
  sseActive = false;
  if (pollingInterval) {
    clearInterval(pollingInterval);
    pollingInterval = setInterval(pollJobStatus, BASE_POLL_INTERVAL);
  }
}

// SSE accelerator: events only trigger a full poll (the stream payload
// lacks the job result the page renders from). While the stream is healthy
// polling slows to a safety net; a done event or stream failure restores
// the fast interval (the terminal poll stops everything itself).
function startJobStream() {
  if (!jobId || jobStreamClose) return;
  let fellBack = false;
  const close = streamJobProgress(jobId, {
    onEvent: (eventName) => {
      streamRetryAttempt = 0;
      if (eventName === "done") {
        jobStreamClose = null;
        restoreFastPolling();
      } else if (!sseActive) {
        sseActive = true;
        if (pollingInterval) {
          clearInterval(pollingInterval);
          pollingInterval = setInterval(
            pollJobStatus,
            SSE_SAFETY_POLL_INTERVAL,
          );
        }
      }
      void pollJobStatus();
    },
    onFallback: () => {
      fellBack = true;
      jobStreamClose = null;
      restoreFastPolling();
      scheduleStreamRetry();
    },
  });
  // The handlers may fire synchronously (constructor failure); do not
  // resurrect a stream reference the fallback already cleared.
  if (!fellBack) {
    jobStreamClose = close;
  }
}

// A dropped stream falls back to fast polling immediately; the stream itself
// is re-armed with bounded backoff so a long creation keeps its accelerator.
function scheduleStreamRetry() {
  if (pageDestroyed || streamRetryTimer || !jobId) return;
  if (backendCompleted || hasFailed) return;
  const delay = Math.min(
    SSE_RETRY_BASE_MS * 2 ** streamRetryAttempt,
    SSE_RETRY_MAX_MS,
  );
  streamRetryAttempt += 1;
  streamRetryTimer = setTimeout(() => {
    streamRetryTimer = null;
    if (pageDestroyed || backendCompleted || hasFailed) return;
    startJobStream();
  }, delay);
}

// loadBinaryPins fails closed: without a trusted Guard binary digest the
// person sees why there is no command instead of an unpinned one.
async function loadBinaryPins() {
  try {
    binaryPin = await getGuardBinaryPins();
  } catch {
    binaryPin = "";
  }
  if (!binaryPin && !pageDestroyed && showInstallCommand) {
    pairingRecoveryError = tr(
      "ui.substrateEnrollment.aConnectionCommandCouldNot",
    );
  }
}

async function recoverPairingCommand() {
  if (pairingRecoveryBusy || !stackId || !showInstallCommand) return;
  pairingRecoveryBusy = true;
  pairingRecoveryError = "";
  try {
    await loadConnectCommand();
    if (installerConnects && !binaryPin) await loadBinaryPins();
    const job = await getJob(pairingJobId || jobId);
    const metadata = normalizeJobResult(job.result);
    const pairing = await renewNodePairing(stackId, metadata || {});
    if (pageDestroyed) return;
    registrationToken = pairing.token;
    pairingTokenExpiresAt = pairing.expires_at;
    pairingTokenIssued = true;
    if (!pairingStartedAt) pairingStartedAt = new Date().toISOString();
  } catch (error) {
    pairingRecoveryError = sanitizeSensitiveText(
      error instanceof Error
        ? error.message
        : tr(
            "ui.stacksCreatingCreation-controller.couldNotPrepareTheConnection",
          ),
    );
  } finally {
    pairingRecoveryBusy = false;
  }
}

function ensurePairingCommandPrepared() {
  if (
    pairingRecoveryBusy ||
    registrationToken ||
    !showInstallCommand ||
    serverProvisioningMode === "connect-remote" ||
    !stackId ||
    !backendCompleted ||
    !agentPairingRequired ||
    connectedServer
  ) {
    return;
  }
  void recoverPairingCommand();
}

async function pollRemoteEnrollmentJob() {
  if (serverProvisioningMode !== "connect-remote" || !pairingJobId) {
    return;
  }
  try {
    const job = await getJob(pairingJobId);
    if (!job) return;
    remoteEnrollmentState = job.state || remoteEnrollmentState;
    remoteEnrollmentStep = job.step || job.current_step || remoteEnrollmentStep;
    remoteEnrollmentMessage =
      job.message ||
      remoteEnrollmentMessage ||
      tr("ui.stacksCreatingCreationRunStatus.connectingToYourNodeOver");
    remoteEnrollmentProgress =
      typeof job.progress === "number"
        ? job.progress
        : remoteEnrollmentProgress;
    if (job.state === "failed" || job.state === "error") {
      remoteEnrollmentFailed = true;
      pairingRecoveryError = remoteEnrollmentFailureText(job);
      return;
    }
    if (job.state === "completed" || job.state === "success") {
      remoteEnrollmentState = job.state;
      remoteEnrollmentFailed = false;
      const resultRecord = asRecord(job.result) ?? {};
      applyPlannedServerTarget(resultRecord);
      stopRemoteEnrollmentPolling();
      if (creationOperation === "add-server" && pairingJobId === jobId) {
        backendCompleted = true;
      }
      if (!pairingStartedAt) {
        pairingStartedAt = new Date().toISOString();
      }
      if (!guardConnectionWaitStartedAt) {
        guardConnectionWaitStartedAt = Date.now();
      }
      startConnectionPolling();
    }
  } catch (error) {
    pairingRecoveryError = sanitizeSensitiveText(
      error instanceof Error
        ? error.message
        : tr("ui.stacksCreatingCreation-controller.couldNotCheckRemoteSSH"),
    );
  }
}

function rolloutAnalyticsInput(
  extra: HomelabCreationEventInput = {},
): HomelabCreationEventInput {
  return {
    stackId,
    jobId,
    serverProvisioningMode,
    creationOperation,
    runtimePhase,
    verificationStatus,
    proofKeyCount: Object.keys(runtimeProof).length,
    identityHandoffPresent: Boolean(stackKitHandoff),
    ...extra,
  };
}

function captureRolloutResultOnce(
  event: "homelab:rollout_completed" | "homelab:rollout_failed",
  input: HomelabCreationEventInput,
) {
  const id = input.jobId?.trim() || jobId || "unknown";
  const key = `${event}:${id}`;
  if (capturedRolloutResultKeys.has(key)) return;
  capturedRolloutResultKeys.add(key);
  captureRolloutEvent(event, input);
}

function captureRolloutEvent(
  event: "homelab:rollout_completed" | "homelab:rollout_failed",
  input: HomelabCreationEventInput,
) {
  if (typeof window === "undefined") return;
  const user = toHomelabAnalyticsUser(authStore.cloudUser);
  if (!user?.authSubject) return;

  const bootstrap = getClientBootstrap();
  void createPostHogClient({
    apiKey: bootstrap.telemetry.posthog.key || undefined,
    host: bootstrap.telemetry.posthog.host || undefined,
    environment: bootstrap.telemetry.posthog.environment || undefined,
    edition:
      bootstrap.kombifyEdition ||
      (authStore.deploymentMode === "saas" ? "saas-embedded" : "selfhost-oss"),
    appVersion: analyticsRelease,
    location: window.location,
  }).capture(event, {
    user,
    properties: {
      ...buildHomelabCreationEventProperties(input),
      deployment_mode: authStore.deploymentMode,
    },
  });
}

function captureCreationFailure(
  job: { id?: string; state?: string; status?: string; step?: string },
  error?: string,
  details?: string,
) {
  const id = job.id?.trim() ?? "";
  if (!id || capturedCreationFailureJobIds.has(id)) return;
  capturedCreationFailureJobIds.add(id);

  const providerInfo = parseManagedRuntimeProviderError(
    `${error ?? ""}\n${details ?? ""}`,
  );
  captureRolloutResultOnce(
    "homelab:rollout_failed",
    rolloutAnalyticsInput({
      jobId: id,
      stackId,
      errorCode:
        providerInfo.code || job.step || job.state || job.status || "failed",
      runtimePhase,
      verificationStatus,
      identityHandoffPresent: Boolean(stackKitHandoff),
    }),
  );
  // Read now: the call may run after the SDK has loaded, when this state moved on.
  const failedStackId = stackId;
  const failedMode = serverProvisioningMode;
  const failedJobState = job.state || job.status || "";
  const failedStep = job.step;
  withSentry((Sentry) => {
    Sentry.withScope((scope) => {
      scope.setTag("component", "stack_creation_ui");
      scope.setTag("flow", "wizard_creation");
      scope.setTag("job_id", id);
      scope.setTag("job_state", failedJobState);
      if (failedStackId) scope.setTag("stack_id", failedStackId);
      if (failedStep) {
        scope.setTag("failed_step", failedStep);
      }
      if (providerInfo.provider) {
        scope.setTag("provider_id", providerInfo.provider);
      }
      if (providerInfo.code) {
        scope.setTag("provider_error_code", providerInfo.code);
      }
      if (providerInfo.category) {
        scope.setTag("provider_error_category", providerInfo.category);
      }
      if (providerInfo.retryHint) {
        scope.setTag("provider_retry_hint", providerInfo.retryHint);
      }
      scope.setContext("stack_creation", {
        job_id: id,
        stack_id: failedStackId,
        mode: failedMode,
        failed_step: failedStep,
        provider_id: providerInfo.provider,
        provider_error_code: providerInfo.code,
        provider_error_category: providerInfo.category,
        provider_retry_hint: providerInfo.retryHint,
        provider_summary: sanitizeSentrySummary(providerInfo.summary),
        error_summary: sanitizeSentrySummary(error),
      });
      scope.setLevel("error");
      Sentry.captureMessage("stack_creation_failed");
    });
  });
}

async function copyToClipboard(text: string, id?: string) {
  const commandId = id || "main";
  try {
    await navigator.clipboard.writeText(text);
    copiedCommand = commandId;
  } catch {
    copiedCommand = `error:${commandId}`;
  }
  setTimeout(() => (copiedCommand = null), 2000);
}

function copyErrorDetails() {
  const details = failedTask?.errorDetails;
  if (!details) return;
  void navigator.clipboard
    .writeText(details)
    .then(() => {
      copiedErrorDetails = true;
      setTimeout(() => (copiedErrorDetails = false), 2000);
    })
    .catch(() => {
      copiedErrorDetails = false;
    });
}

// Names the servers a Modern failure sentence speaks of, once per failure.
async function loadModernServerNames() {
  const failure = modernLinkFailure;
  if (!failure || !stackId) return;
  const ids = modernFailureServerIds(failure, modernRollout);
  if (ids.every((id) => modernServerNames[id])) return;
  try {
    const servers = await listCanonicalServers(stackId);
    const names: Record<string, string> = { ...modernServerNames };
    for (const server of servers) {
      if (server.id && server.name) names[server.id] = server.name;
    }
    modernServerNames = names;
  } catch {
    // Without the names the failure keeps its general help.
  }
}

function applyJobResult(result: Record<string, unknown>) {
  // A directly issued token keeps its own expiry; jobs carry only metadata.
  if (!pairingTokenIssued && (!pairingJobId || pairingJobId === jobId)) {
    pairingTokenExpiresAt =
      getString(result, ["token_expires_at"]) || pairingTokenExpiresAt;
  }
  expectedDeviceName =
    expectedDeviceName || getString(result, ["server_remote_host"]);
  stackId = getString(result, ["stack_id"]) || stackId;
  runtimePhase = getString(result, ["runtime_phase"]);
  const nextServerId = getString(result, ["runtime_server_id"]);
  if (nextServerId) pendingHomeAddressServerId = nextServerId;
  const nextHomeEmail = getString(result, ["home_address_email"]);
  if (nextHomeEmail && !pendingHomeAddressEmail) pendingHomeAddressEmail = nextHomeEmail;
  if (runtimePhase !== "awaiting_home_address") {
    pendingHomeAddressConfirmed = false;
    pendingHomeAddressError = "";
  }
  verificationStatus = getString(result, ["verification_status"]);
  stackKitHandoff = extractStackKitIdentityHandoff(result);
  modernRollout = extractModernRollout(result);
  modernLinkFailure = extractModernLinkFailure(result);
  void loadModernServerNames();
  const nextLease = extractLeaseSummary(result);
  lease = nextLease;
  creationOperation =
    normalizeCreationOperation(getString(result, ["creation_operation"])) ||
    (result.managed_runtime_addition === true ? "add-server" : "") ||
    creationOperation;

  const mode = getString(result, ["server_provisioning_mode"]);
  if (isServerProvisioningMode(mode)) {
    serverProvisioningMode = mode;
    if (mode === "kombify-cloud" && creationOperation === "stack") {
      ensureRuntimeTaskList();
    }
  }
  syncTaskListForOperation();

  const proof = asRecord(result.runtime_proof);
  runtimeProof = proof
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
  e2eProof = asRecord(result.e2e_proof);
  const simulationProof = asRecord(proof?.simulation);
  simulationPreviewStatus =
    getString(result, ["simulation_preview_status"]) ||
    getString(simulationProof, ["status"]) ||
    simulationPreviewStatus;
  simulationPreviewUrl =
    getString(result, ["simulation_preview_url"]) ||
    getString(simulationProof, ["preview_url"]) ||
    simulationPreviewUrl;
  simulationPreviewExpiresAt =
    getString(result, ["simulation_preview_expires_at"]) ||
    getString(simulationProof, ["expires_at"]) ||
    simulationPreviewExpiresAt;

  const backendRequirements = asRecord(result.requirements);
  if (backendRequirements) {
    requirements = backendRequirements as unknown as DeploymentRequirements;
  }
  applyJoinServerBaseline(result.existing_server_ids);
  applyPlannedServerTarget(result);
}

// The owner-scoped run ledger is the Wizard resume authority. Explicit URL
// parameters identify an immediate handoff; a dashboard resume without
// parameters adopts only a run that still needs attention.
async function adoptActiveWizardRun(expectedJobId = ""): Promise<boolean> {
  try {
    const run = await getActiveWizardRun();
    if (!run || (!expectedJobId && !wizardRunNeedsAttention(run))) {
      return false;
    }
    const result = (run.result ?? {}) as Record<string, unknown>;
    applianceReceipt = readApplianceReceipt(result.appliance);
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
    jobId = ledgerJobId;
    stackId = stackId || run.kit_deployment_id || "";
    const resultName = typeof result.name === "string" ? result.name : "";
    if (resultName) stackName = resultName;
    if (result.kit_assignment_mode === "join") {
      creationOperation = "add-server";
    } else if (result.kit_assignment_mode === "extend") {
      creationOperation = "add-use-case";
    }
    const mode = getString(resume, ["server_provisioning_mode"]);
    if (isServerProvisioningMode(mode)) {
      serverProvisioningMode = mode;
    }
    remoteServerHost =
      getString(resume, ["remote_server_host"]) || remoteServerHost;
    remoteServerUser =
      getString(resume, ["remote_server_user"]) || remoteServerUser;
    const remotePort = Number(resume?.remote_server_port ?? 0);
    if (Number.isInteger(remotePort) && remotePort > 0) {
      remoteServerPort = remotePort;
    }
    expectedDeviceName =
      getString(resume, ["expected_device_name"]) || expectedDeviceName;
    ownerSeedExpected = getBoolean(resume, ["owner_seed_expected"]);
    const ownerSummary = asRecord(resume?.owner_seed_summary);
    if (ownerSeedExpected && ownerSummary) {
      ownerSeedSummary = {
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
    if (run.pairing_job_id && run.pairing_job_id !== jobId) {
      pairingJobId = run.pairing_job_id;
    }
    if (run.pairing_job_id && !pairingStartedAt) {
      pairingStartedAt = run.updated_at || run.created_at || "";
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
async function adoptSetupJobOfPairing() {
  if (jobId || !pairingJobId || !stackId) return;
  if (creationOperation !== "stack") {
    jobId = pairingJobId;
    return;
  }
  try {
    const setups = await listJobs({
      kitDeploymentId: stackId,
      type: "provision",
      limit: 1,
    });
    jobId = setups.items[0]?.id || pairingJobId;
  } catch {
    jobId = pairingJobId;
  }
}

// A run whose setup job has finished is no longer the active run, and that job
// does not say how the server connects. The pairing job does, so opening or
// reloading this page still shows the command for the owner's own server.
async function adoptPairingTransport() {
  if (serverProvisioningMode !== "legacy" || !pairingJobId) return;
  try {
    const job = await getJob(pairingJobId);
    const mode = getString(normalizeJobResult(job?.result), [
      "server_provisioning_mode",
    ]);
    if (isServerProvisioningMode(mode)) serverProvisioningMode = mode;
  } catch (error) {
    console.warn("Pairing job lookup failed:", error);
  }
}

function beginJobTracking() {
  if (!jobId || pageDestroyed) return;
  restoreTaskTimeline();
  stopPolling();
  pollErrorCount = 0;
  nextPollAttemptAt = 0;
  streamRetryAttempt = 0;
  pollingInProgress = false;
  void pollJobStatus();
  pollingInterval = setInterval(pollJobStatus, BASE_POLL_INTERVAL);
  startJobStream();
}

function resetCreationState() {
  stopPolling();
  stopConnectionPolling();
  stackName = "";
  stackId = "";
  jobId = "";
  applianceReceipt = undefined;
  creationOperation = "stack";
  registrationToken = "";
  stackKitHandoff = null;
  lease = null;
  runtimePhase = "";
  pendingHomeAddressServerId = "";
  pendingHomeAddressEmail = "";
  pendingHomeAddressConfirmed = false;
  pendingHomeAddressError = "";
  switchingPendingHomeOnly = false;
  verificationStatus = "";
  runtimeProof = {};
  simulationPreviewStatus = "";
  simulationPreviewUrl = "";
  simulationPreviewExpiresAt = "";
  e2eProof = null;
  tasks = createTaskList();
  latestJobMessage = "";
  jobState = "";
  jobWaitReason = "";
  jobNextResumeAt = "";
  jobResumeAvailableAt = "";
  jobResumeAvailable = false;
  pollingInterval = null;
  requirements = null;
  serverProvisioningMode = "legacy";
  remoteServerHost = "";
  remoteServerUser = "";
  remoteServerPort = null;
  serverUrl = "";
  connectAddressMissing = false;
  lanBridge = null;
  copiedCommand = null;
  copiedErrorDetails = false;
  showAllCommands = false;
  backendCompleted = false;
  resetDegradedCompletion();
  jobType = "";
  pairingTokenExpiresAt = "";
  pairingStartedAt = "";
  expectedDeviceName = "";
  plannedServerId = "";
  guardConnectionWaitStartedAt = 0;
  existingServerIds = new Set<string>();
  existingServerBaselineKnown = false;
  connectedServer = null;
  connectionPollError = "";
  connectionPollingInProgress = false;
  connectionPollingInterval = null;
  remoteEnrollmentPollingInterval = null;
  connectionClock = Date.now();
  ownerSeedExpected = false;
  ownerSeedSummary = null;
  pollErrorCount = 0;
  connectionIssue = "";
  taskTimelineMemo = {};
  pairingJobId = "";
  homelabUnreachable = false;
  sshSignInRejected = false;
  pairingTokenIssued = false;
  pairingRecoveryBusy = false;
  pairingRecoveryError = "";
  jobStreamClose = null;
  sseActive = false;
  pageDestroyed = false;
  pollingInProgress = false;
  retryingRollout = false;
  retryError = "";
  jobRetryable = undefined;
  initError = null;
  capturedCreationFailureJobIds.clear();
  capturedRolloutResultKeys.clear();
}

function pollWhenVisible() {
  if (document.visibilityState !== "visible" || !jobId || !pollingInterval) {
    return;
  }
  nextPollAttemptAt = 0;
  void pollJobStatus();
}

async function mount() {
  resetCreationState();
  document.addEventListener("visibilitychange", pollWhenVisible);
  progressClock = Date.now();
  progressClockTimer ??= setInterval(() => {
    progressClock = Date.now();
  }, 1000);

  // URL identifies the immediate handoff; the ledger supplies durable
  // context and is also sufficient for dashboard/cross-device resume.
  const params = new URLSearchParams(window.location.search);
  jobId = params.get("job_id") || params.get("job") || "";
  stackName =
    params.get("name") ||
    tr("ui.stacksCreatingCreation-controller.newStackKitDeployment");
  stackId = params.get("stack_id") || params.get("stack") || "";
  creationOperation =
    normalizeCreationOperation(params.get("operation")) || "stack";
  syncTaskListForOperation();
  await adoptActiveWizardRun(jobId);
  if (pageDestroyed) return;
  pairingJobId = pairingJobId || params.get("pairing_job_id") || "";
  await adoptPairingTransport();
  if (pageDestroyed) return;
  await adoptSetupJobOfPairing();
  if (pageDestroyed) return;
  syncTaskListForOperation();

  if (!jobId && !hasFailed) {
    initError = tr(
      "ui.stacksCreatingCreation-controller.missingJobReferencePleaseStart",
    );
    tasks = updateTasksWithError(tasks, {
      error: tr("ui.stacksCreatingCreation-controller.noJobFound"),
      error_details: tr(
        "ui.stacksCreatingCreation-controller.thisPageRequiresAJob",
      ),
    });
  }

  try {
    await loadConnectCommand();
  } catch {
    pairingRecoveryError = tr("connect.unavailable");
  }
  if (pageDestroyed) return;
  void loadBinaryPins();

  if (jobId) {
    beginJobTracking();
    startRemoteEnrollmentPolling();
    if (
      remoteEnrollmentSucceeded ||
      serverProvisioningMode === "connect-remote"
    ) {
      void pollRemoteEnrollmentJob();
      startConnectionPolling();
    }
  }
}

function unmount() {
  pageDestroyed = true;
  document.removeEventListener("visibilitychange", pollWhenVisible);
  if (progressClockTimer) clearInterval(progressClockTimer);
  progressClockTimer = null;
  stopPolling();
  stopRepairPolling();
  stopRemoteEnrollmentPolling();
  stopConnectionPolling();
}

function goToStack() {
  const params = new URLSearchParams();
  if (stackId) params.set("stack", stackId);
  if (!modernResult && !homelabInstalled) params.set("phase", "review");
  goto(`/dashboard?${params.toString()}`);
}

// Structured operation context for a Companion handoff: identifiers, the
// step it stopped at or the components it completed without, reason codes.
// Only identifiers and codes; the visible error text is sanitized separately.
function operationContext(): ErrorAiOperationContext {
  const degraded = degradedCompletion !== null;
  return {
    outcome: degraded ? "completed_degraded" : "failed",
    jobId: jobId || undefined,
    stackId: stackId || undefined,
    leaseId: lease?.id || undefined,
    serverId: operationRefs.serverId || connectedServer?.id || undefined,
    agentId: operationRefs.agentId,
    failedStep: degraded ? undefined : failedTaskId || undefined,
    reasonCodes: [
      ...operationRefs.reasonCodes,
      ...degradedComponents.map((component) => component.reasonCode),
    ].filter((code, index, all) => code && all.indexOf(code) === index),
    degradedComponents: degradedComponents.map((component) => ({
      component: component.component,
      reasonCode: component.reasonCode || undefined,
      stage: component.stage,
      retryable: component.retryable,
      repairStatus: component.repairStatus,
    })),
  };
}

// What kombify Cloud's Companion is told about this page while it is embedded:
// the deployment, where the run stands and the ids an agent needs to look it
// up. Ids and codes only; the visible error text stays on the page.
let viewContext = $derived.by<ViewContextDetails>(() => {
  const degraded = degradedCompletion !== null;
  const state = isComplete
    ? degraded
      ? "creation_degraded"
      : "creation_completed"
    : hasFailed
      ? "creation_failed"
      : jobState === "waiting"
        ? "creation_waiting"
        : "creation_running";
  const context = operationContext();
  return {
    state,
    subject: stackId
      ? {
          resourceType: "stackkit_deployment",
          resourceId: stackId,
          label: stackName,
        }
      : undefined,
    facts: {
      stackId: context.stackId,
      jobId: context.jobId,
      jobType: jobType || undefined,
      leaseId: context.leaseId,
      serverId: context.serverId,
      failedStep: context.failedStep,
      reasonCode: context.reasonCodes?.[0],
      outcome:
        state === "creation_failed"
          ? "failed"
          : state === "creation_degraded"
            ? "completed_degraded"
            : state === "creation_completed"
              ? "completed"
              : undefined,
    },
  };
});

function askCompanionWith(question: string) {
  const facts = buildOperationContextLines(operationContext());
  companion.ask(facts.length ? `${question}\n\n${facts.join("\n")}` : question);
}

// The error the user reads on a failed task, scrubbed of secrets and capped.
function failureErrorText(task: Task): string {
  const error = [task.errorMessage, task.errorDetails]
    .map((part) => part?.trim() ?? "")
    .filter((part, index, parts) => part && parts.indexOf(part) === index)
    .join("\n\n");
  return sanitizeSensitiveText(error).slice(0, 2_000);
}

// The failure as the user sees it, handed to the Companion: a failure that
// never reached the backend has no job its tools could read.
function askCompanionAboutFailure() {
  if (failedTask) askCompanionWith(tr("ui.aiHandover.diagnosePrompt"));
}

// The same failure for the host's Companion when this page is embedded in
// kombify Cloud (Homelab's own Companion is not mounted there).
let failureHandoverContext = $derived.by<ErrorAiHandoverContext | null>(() => {
  const task = failedTask;
  if (!task) return null;
  const operation = operationContext();
  return createErrorAiHandoverContext({
    surface: "stacks.creating",
    title: handoffMissingFailure
      ? tr("ui.stacksCreatingCreationProgress.rolloutIncomplete")
      : tr("ui.stacksCreatingCreationProgress.creationFailed"),
    userMessage: failureErrorText(task),
    phase: failedTaskId || undefined,
    phaseLabel: task.label,
    resourceId: stackId || undefined,
    resourceName: stackName || undefined,
    route: window.location.pathname,
    appVersion,
    retryable: jobRetryable,
    reasonCode: operation.reasonCodes?.[0],
    operation,
    incidentEnvelope: operationRefs.incidentEnvelope,
  });
});

function askCompanionAboutDegraded() {
  if (!degradedCompletion) return;
  askCompanionWith(
    tr("ui.stacksCreatingCreationDegraded.askCompanionPrompt", {
      operation: creationHeaderLabel,
      components: degradedComponents
        .map((component) => degradedComponentTitle(component.component))
        .join(", "),
    }),
  );
}

function resetDegradedCompletion() {
  stopRepairPolling();
  degradedCompletion = null;
  repairTrackers = {};
  operationRefs = { reasonCodes: [] };
}

function stopRepairPolling() {
  for (const timer of repairPollTimers.values()) clearTimeout(timer);
  repairPollTimers.clear();
}

function setRepairTracker(component: string, tracker: RepairTracker) {
  repairTrackers = { ...repairTrackers, [component]: tracker };
}

// Automatic repairs already running on the server are followed through their
// own job, so the row reflects the repair rather than the finished rollout.
function trackAutomaticRepairs(degraded: DegradedCompletion) {
  for (const component of degraded.components) {
    const repair = component.repair;
    if (
      repair?.jobId &&
      (repair.status === "scheduled" || repair.status === "running") &&
      !repairTrackers[component.component]
    ) {
      setRepairTracker(component.component, {
        status: repair.status,
        jobId: repair.jobId,
      });
      scheduleRepairPoll(component.component, repair.jobId);
    }
  }
}

function scheduleRepairPoll(component: string, repairJobId: string) {
  if (pageDestroyed) return;
  clearTimeout(repairPollTimers.get(component));
  repairPollTimers.set(
    component,
    setTimeout(
      () => void pollRepairJob(component, repairJobId),
      REPAIR_POLL_INTERVAL,
    ),
  );
}

async function pollRepairJob(component: string, repairJobId: string) {
  repairPollTimers.delete(component);
  if (pageDestroyed || repairTrackers[component]?.jobId !== repairJobId) return;
  try {
    const job = await getJob(repairJobId);
    if (repairTrackers[component]?.jobId !== repairJobId) return;
    const state = job.state || "pending";
    if (state === "completed" || state === "success") {
      setRepairTracker(component, { status: "repaired", jobId: repairJobId });
      return;
    }
    if (state === "failed" || state === "error" || state === "canceled") {
      setRepairTracker(component, {
        status: "failed",
        jobId: repairJobId,
        message: job.user_guidance?.title || undefined,
      });
      return;
    }
    // A queued automatic repair stays "scheduled" until its job runs.
    if (isRunningJobStatus(state)) {
      setRepairTracker(component, { status: "running", jobId: repairJobId });
    }
  } catch (error) {
    console.warn("Repair job lookup failed:", error);
  }
  scheduleRepairPoll(component, repairJobId);
}

async function repairDegradedComponent(component: string) {
  if (!stackId || repairTrackers[component]?.status === "requesting") return;
  setRepairTracker(component, { status: "requesting" });
  try {
    const response = await repairStackComponent(stackId, { component });
    if (!response.job_id) {
      throw new Error(
        tr("ui.stacksCreatingCreationDegraded.repairNotAccepted"),
      );
    }
    setRepairTracker(component, { status: "running", jobId: response.job_id });
    scheduleRepairPoll(component, response.job_id);
  } catch (error) {
    const parsed = parseApiError(error);
    const guidance = parsed.outcome ? resolveGuidance(parsed.outcome) : null;
    setRepairTracker(component, {
      status: "denied",
      message: sanitizeSensitiveText(guidance?.title || parsed.message).slice(
        0,
        300,
      ),
    });
  }
}

function retryFromStart() {
  if (stackId) {
    clearJoinWizardIdempotencyKeys(stackId);
  }
  const flow = { "add-server": "servers", "add-use-case": "use-cases" } as const;
  goto(
    creationOperation !== "stack" && stackId
      ? `/stacks/${encodeURIComponent(stackId)}/${flow[creationOperation]}/new`
      : NEW_SERVER_CREATION_HREF,
  );
}

async function handleFailurePrimaryAction() {
  if (failureRetryDispatch?.kind === "rollout") {
    await retryStackKitRollout();
    return;
  }
  if (
    failureRetryDispatch?.kind === "deploy" ||
    failureRetryDispatch?.kind === "provision"
  ) {
    await retryStackLifecycle(failureRetryDispatch.kind);
    return;
  }
  retryFromStart();
}

async function retryStackLifecycle(kind: "deploy" | "provision") {
  if (!stackId || !jobId || retryingRollout) return;
  const failedJobId = jobId;
  const retryStackId = stackId;
  retryError = "";
  retryingRollout = true;
  try {
    const idempotencyKey = mintStackLifecycleRetryIdempotencyKey(
      retryStackId,
      failedJobId,
      kind,
    );
    const response =
      kind === "deploy"
        ? await deployStack(retryStackId, idempotencyKey)
        : await provisionStack(retryStackId, idempotencyKey);
    await continueWithAcceptedRollout(
      response,
      kind === "deploy"
        ? tr("ui.stacksCreatingCreation-controller.retryingDeployment")
        : tr("ui.stacksCreatingCreation-controller.retryingServerProvisioning"),
    );
    clearStackLifecycleRetryIdempotencyKey(
      retryStackId,
      failedJobId,
      kind,
      idempotencyKey,
    );
  } catch (error) {
    retryError =
      error instanceof Error
        ? error.message
        : tr(
            "ui.stacksCreatingCreation-controller.couldNotStartLifecycleRetry",
          );
  } finally {
    retryingRollout = false;
  }
}

function resetTasksForRolloutRetry(): Task[] {
  const next = createRuntimeTaskList();
  const retryStartIndex = next.findIndex(
    (task) => task.id === "prepare_rollout",
  );
  return next.map((task, index) =>
    retryStartIndex >= 0 && index < retryStartIndex
      ? { ...task, status: "completed" as const }
      : task,
  );
}

async function retryStackKitRollout() {
  if (!stackId || retryingRollout) return;
  retryError = "";
  retryingRollout = true;
  try {
    if (!jobId || (!lease?.id && !modernRolloutRetry)) {
      retryError = tr(
        "ui.stacksCreatingCreation-controller.rolloutRetryRequiresTheExact",
      );
      return;
    }
    const response = await retryStackRollout(stackId, {
      source_job_id: jobId,
      ...(lease?.id ? { lease_id: lease.id } : {}),
    });
    await continueWithAcceptedRollout(
      response,
      tr("ui.stacksCreatingCreation-controller.retryingRolloutOnTheExisting"),
    );
  } catch (error) {
    retryError =
      error instanceof Error
        ? error.message
        : tr("ui.stacksCreatingCreation-controller.couldNotStartRolloutRetry");
  } finally {
    retryingRollout = false;
  }
}

async function resumeOverdueManagedRuntime() {
  if (!stackId || !jobId || retryingRollout) return;
  const leaseId = lease?.id?.trim() || "";
  if (!leaseId) {
    retryError = tr(
      "ui.stacksCreatingCreation-controller.managedRolloutRecoveryWasNot",
    );
    return;
  }
  retryError = "";
  retryingRollout = true;
  try {
    const response = await resumeStackEnrollment(stackId, {
      job_id: jobId,
      lease_id: leaseId,
    });
    await continueWithAcceptedRollout(
      response,
      tr("ui.stacksCreatingCreation-controller.recoveringRolloutOnTheExact"),
    );
  } catch (error) {
    retryError =
      error instanceof Error
        ? error.message
        : tr("ui.stacksCreatingCreation-controller.couldNotResumeTheOverdue");
  } finally {
    retryingRollout = false;
  }
}

/**
 * `walletItemId` rebinds the stack to another Wallet server access item;
 * `password` replaces the stored one of a Homelab with its own vault.
 */
async function retryRemoteSSHEnrollment(
  walletItemId?: string,
  password?: string,
) {
  if (!stackId || retryingRollout) return;
  retryError = "";
  pairingRecoveryError = "";
  homelabUnreachable = false;
  sshSignInRejected = false;
  retryingRollout = true;
  remoteEnrollmentFailed = false;
  remoteEnrollmentActive = true;
  remoteEnrollmentMessage = tr(
    "ui.stacksCreatingCreation-controller.retryingSSHEnrollmentOnThe",
  );
  try {
    const response = await resumeRemoteEnrollment(stackId, {
      pairing_job_id: pairingJobId || undefined,
      ...(walletItemId ? { ssh_wallet_item_id: walletItemId } : {}),
      ...(password ? { password } : {}),
    });
    const nextPairingJobId = response.pairing_job_id?.trim() || "";
    if (nextPairingJobId) {
      pairingJobId = nextPairingJobId;
      if (creationOperation === "add-server" && !jobId) {
        jobId = nextPairingJobId;
      }
    }
    if (response.server_remote_host) {
      remoteServerHost = response.server_remote_host;
    }
    if (response.server_remote_user) {
      remoteServerUser = response.server_remote_user;
    }
    if (response.server_remote_port) {
      remoteServerPort = response.server_remote_port;
    }
    applyPlannedServerTarget(response as unknown as Record<string, unknown>);
    guardConnectionWaitStartedAt = Date.now();
    if (!pollingInterval && pairingJobId) {
      pollingInterval = setInterval(pollJobStatus, BASE_POLL_INTERVAL);
      void pollJobStatus();
    }
  } catch (error) {
    remoteEnrollmentFailed = true;
    remoteEnrollmentActive = false;
    pairingRecoveryError = sanitizeSensitiveText(
      error instanceof Error
        ? error.message
        : tr("ui.stacksCreatingCreation-controller.couldNotRetryRemoteSSH"),
    );
  } finally {
    retryingRollout = false;
  }
}

async function continueWithAcceptedRollout(
  response: StackJobAcceptedResponse,
  message: string,
) {
  if (!response.job_id) {
    throw new Error(
      tr("ui.stacksCreatingCreation-controller.rolloutRecoveryDidNotReturn"),
    );
  }
  stopPolling();
  jobId = response.job_id;
  backendCompleted = false;
  resetDegradedCompletion();
  pollErrorCount = 0;
  pollingInProgress = false;
  jobState = "";
  jobRetryable = undefined;
  jobWaitReason = "";
  jobNextResumeAt = "";
  jobResumeAvailableAt = "";
  jobResumeAvailable = false;
  latestJobMessage = message;
  tasks = resetTasksForRolloutRetry();

  const params = new URLSearchParams();
  params.set("job_id", jobId);
  params.set("stack_id", stackId);
  if (stackName) params.set("name", stackName);
  params.set("phase", "rollout");
  // SvelteKit 3 merges noScroll/keepFocus into `reset`; `noScroll: true`
  // is `reset: false`.
  await goto(`/stacks/creating?${params.toString()}`, {
    replaceState: true,
    reset: false,
  });

  beginJobTracking();
}

// Another tab, a reload or the backend recovery handed this run to a new job.
// The run continues there: a failed view is reset to the retry position, a
// running one keeps its reached progress.
async function followReplacementJob(replacementJobId: string) {
  stopPolling();
  jobId = replacementJobId;
  backendCompleted = false;
  resetDegradedCompletion();
  jobState = "";
  jobRetryable = undefined;
  jobWaitReason = "";
  jobNextResumeAt = "";
  jobResumeAvailableAt = "";
  jobResumeAvailable = false;
  if (tasks.some((task) => task.status === "failed")) {
    tasks = resetTasksForRolloutRetry();
  }
  const params = new URLSearchParams(window.location.search);
  params.set("job_id", replacementJobId);
  params.delete("job");
  await goto(`/stacks/creating?${params.toString()}`, {
    replaceState: true,
    reset: false,
  });
  if (pageDestroyed || jobId !== replacementJobId) return;
  beginJobTracking();
}

// Retry the job read now instead of waiting for the backoff.
function reconnect() {
  if (!jobId) return;
  beginJobTracking();
}

function copyToken() {
  navigator.clipboard.writeText(registrationToken);
}

function toggleAllCommands() {
  showAllCommands = !showAllCommands;
}

export const creation = {
  get stackName() {
    return stackName;
  },
  set stackName(value: typeof stackName) {
    stackName = value;
  },
  get stackId() {
    return stackId;
  },
  set stackId(value: typeof stackId) {
    stackId = value;
  },
  get jobId() {
    return jobId;
  },
  set jobId(value: typeof jobId) {
    jobId = value;
  },
  get applianceReceipt() {
    return applianceReceipt;
  },
  set applianceReceipt(value: typeof applianceReceipt) {
    applianceReceipt = value;
  },
  get creationOperation() {
    return creationOperation;
  },
  set creationOperation(value: typeof creationOperation) {
    creationOperation = value;
  },
  get registrationToken() {
    return registrationToken;
  },
  set registrationToken(value: typeof registrationToken) {
    registrationToken = value;
  },
  get stackKitHandoff() {
    return stackKitHandoff;
  },
  set stackKitHandoff(value: typeof stackKitHandoff) {
    stackKitHandoff = value;
  },
  get lease() {
    return lease;
  },
  set lease(value: typeof lease) {
    lease = value;
  },
  get runtimePhase() {
    return runtimePhase;
  },
  set runtimePhase(value: typeof runtimePhase) {
    runtimePhase = value;
  },
  get verificationStatus() {
    return verificationStatus;
  },
  set verificationStatus(value: typeof verificationStatus) {
    verificationStatus = value;
  },
  get runtimeProof() {
    return runtimeProof;
  },
  set runtimeProof(value: typeof runtimeProof) {
    runtimeProof = value;
  },
  get simulationPreviewStatus() {
    return simulationPreviewStatus;
  },
  set simulationPreviewStatus(value: typeof simulationPreviewStatus) {
    simulationPreviewStatus = value;
  },
  get simulationPreviewUrl() {
    return simulationPreviewUrl;
  },
  set simulationPreviewUrl(value: typeof simulationPreviewUrl) {
    simulationPreviewUrl = value;
  },
  get simulationPreviewExpiresAt() {
    return simulationPreviewExpiresAt;
  },
  set simulationPreviewExpiresAt(value: typeof simulationPreviewExpiresAt) {
    simulationPreviewExpiresAt = value;
  },
  get e2eProof() {
    return e2eProof;
  },
  set e2eProof(value: typeof e2eProof) {
    e2eProof = value;
  },
  get tasks() {
    return shownTasks;
  },
  set tasks(value: typeof tasks) {
    tasks = value;
  },
  get latestJobMessage() {
    return latestJobMessage;
  },
  set latestJobMessage(value: typeof latestJobMessage) {
    latestJobMessage = value;
  },
  get jobState() {
    return jobState;
  },
  set jobState(value: typeof jobState) {
    jobState = value;
  },
  get jobWaitReason() {
    return jobWaitReason;
  },
  set jobWaitReason(value: typeof jobWaitReason) {
    jobWaitReason = value;
  },
  get jobNextResumeAt() {
    return jobNextResumeAt;
  },
  set jobNextResumeAt(value: typeof jobNextResumeAt) {
    jobNextResumeAt = value;
  },
  get jobResumeAvailableAt() {
    return jobResumeAvailableAt;
  },
  set jobResumeAvailableAt(value: typeof jobResumeAvailableAt) {
    jobResumeAvailableAt = value;
  },
  get jobResumeAvailable() {
    return jobResumeAvailable;
  },
  set jobResumeAvailable(value: typeof jobResumeAvailable) {
    jobResumeAvailable = value;
  },
  get pollingInterval() {
    return pollingInterval;
  },
  set pollingInterval(value: typeof pollingInterval) {
    pollingInterval = value;
  },
  get requirements() {
    return requirements;
  },
  set requirements(value: typeof requirements) {
    requirements = value;
  },
  get serverProvisioningMode() {
    return serverProvisioningMode;
  },
  set serverProvisioningMode(value: typeof serverProvisioningMode) {
    serverProvisioningMode = value;
  },
  get remoteServerHost() {
    return remoteServerHost;
  },
  set remoteServerHost(value: typeof remoteServerHost) {
    remoteServerHost = value;
  },
  get remoteServerUser() {
    return remoteServerUser;
  },
  set remoteServerUser(value: typeof remoteServerUser) {
    remoteServerUser = value;
  },
  get remoteServerPort() {
    return remoteServerPort;
  },
  set remoteServerPort(value: typeof remoteServerPort) {
    remoteServerPort = value;
  },
  get serverUrl() {
    return serverUrl;
  },
  set serverUrl(value: typeof serverUrl) {
    serverUrl = value;
  },
  get copiedCommand() {
    return copiedCommand;
  },
  set copiedCommand(value: typeof copiedCommand) {
    copiedCommand = value;
  },
  get copiedErrorDetails() {
    return copiedErrorDetails;
  },
  set copiedErrorDetails(value: typeof copiedErrorDetails) {
    copiedErrorDetails = value;
  },
  get showAllCommands() {
    return showAllCommands;
  },
  set showAllCommands(value: typeof showAllCommands) {
    showAllCommands = value;
  },
  get backendCompleted() {
    return backendCompleted;
  },
  set backendCompleted(value: typeof backendCompleted) {
    backendCompleted = value;
  },
  get jobType() {
    return jobType;
  },
  set jobType(value: typeof jobType) {
    jobType = value;
  },
  get pairingTokenExpiresAt() {
    return pairingTokenExpiresAt;
  },
  set pairingTokenExpiresAt(value: typeof pairingTokenExpiresAt) {
    pairingTokenExpiresAt = value;
  },
  get pairingStartedAt() {
    return pairingStartedAt;
  },
  set pairingStartedAt(value: typeof pairingStartedAt) {
    pairingStartedAt = value;
  },
  get expectedDeviceName() {
    return expectedDeviceName;
  },
  set expectedDeviceName(value: typeof expectedDeviceName) {
    expectedDeviceName = value;
  },
  get existingServerIds() {
    return existingServerIds;
  },
  set existingServerIds(value: typeof existingServerIds) {
    existingServerIds = value;
  },
  get existingServerBaselineKnown() {
    return existingServerBaselineKnown;
  },
  set existingServerBaselineKnown(value: typeof existingServerBaselineKnown) {
    existingServerBaselineKnown = value;
  },
  get connectedServer() {
    return connectedServer;
  },
  set connectedServer(value: typeof connectedServer) {
    connectedServer = value;
  },
  get connectionPollError() {
    return connectionPollError;
  },
  set connectionPollError(value: typeof connectionPollError) {
    connectionPollError = value;
  },
  get connectionPollingInProgress() {
    return connectionPollingInProgress;
  },
  set connectionPollingInProgress(value: typeof connectionPollingInProgress) {
    connectionPollingInProgress = value;
  },
  get connectionPollingInterval() {
    return connectionPollingInterval;
  },
  set connectionPollingInterval(value: typeof connectionPollingInterval) {
    connectionPollingInterval = value;
  },
  get connectionClock() {
    return connectionClock;
  },
  set connectionClock(value: typeof connectionClock) {
    connectionClock = value;
  },
  get ownerSeedExpected() {
    return ownerSeedExpected;
  },
  set ownerSeedExpected(value: typeof ownerSeedExpected) {
    ownerSeedExpected = value;
  },
  get ownerSeedSummary() {
    return ownerSeedSummary;
  },
  set ownerSeedSummary(value: typeof ownerSeedSummary) {
    ownerSeedSummary = value;
  },
  get pollErrorCount() {
    return pollErrorCount;
  },
  set pollErrorCount(value: typeof pollErrorCount) {
    pollErrorCount = value;
  },
  get pairingJobId() {
    return pairingJobId;
  },
  set pairingJobId(value: typeof pairingJobId) {
    pairingJobId = value;
  },
  get pairingTokenIssued() {
    return pairingTokenIssued;
  },
  set pairingTokenIssued(value: typeof pairingTokenIssued) {
    pairingTokenIssued = value;
  },
  get pairingRecoveryBusy() {
    return pairingRecoveryBusy;
  },
  set pairingRecoveryBusy(value: typeof pairingRecoveryBusy) {
    pairingRecoveryBusy = value;
  },
  get pairingRecoveryError() {
    return pairingRecoveryError;
  },
  set pairingRecoveryError(value: typeof pairingRecoveryError) {
    pairingRecoveryError = value;
  },
  get jobStreamClose() {
    return jobStreamClose;
  },
  set jobStreamClose(value: typeof jobStreamClose) {
    jobStreamClose = value;
  },
  get sseActive() {
    return sseActive;
  },
  set sseActive(value: typeof sseActive) {
    sseActive = value;
  },
  get pageDestroyed() {
    return pageDestroyed;
  },
  set pageDestroyed(value: typeof pageDestroyed) {
    pageDestroyed = value;
  },
  get pollingInProgress() {
    return pollingInProgress;
  },
  set pollingInProgress(value: typeof pollingInProgress) {
    pollingInProgress = value;
  },
  get retryingRollout() {
    return retryingRollout;
  },
  set retryingRollout(value: typeof retryingRollout) {
    retryingRollout = value;
  },
  get retryError() {
    return retryError;
  },
  set retryError(value: typeof retryError) {
    retryError = value;
  },
  get jobRetryable() {
    return jobRetryable;
  },
  set jobRetryable(value: typeof jobRetryable) {
    jobRetryable = value;
  },
  get initError() {
    return initError;
  },
  set initError(value: typeof initError) {
    initError = value;
  },
  get showInstallCommand() {
    return showInstallCommand;
  },
  get oneLinerPreviewRequired() {
    return oneLinerPreviewRequired;
  },
  get waitingForProviderProvision() {
    return waitingForProviderProvision;
  },
  get waitingForManagedRuntime() {
    return waitingForManagedRuntime;
  },
  get nextResumeLabel() {
    return nextResumeLabel;
  },
  get agentPairingRequired() {
    return agentPairingRequired;
  },
  get agentPairingWaiting() {
    return agentPairingWaiting;
  },
  get awaitingHomeAddress() {
    return awaitingHomeAddress;
  },
  get pendingHomeAddressServerId() {
    return pendingHomeAddressServerId;
  },
  get pendingHomeAddressEmail() {
    return pendingHomeAddressEmail;
  },
  get pendingHomeAddressError() {
    return pendingHomeAddressError;
  },
  get switchingPendingHomeOnly() {
    return switchingPendingHomeOnly;
  },
  setPendingHomeAddressEmail(email: string) {
    pendingHomeAddressEmail = email;
    pendingHomeAddressError = "";
  },
  onPendingHomeAddressConfirmed() {
    pendingHomeAddressError = "";
    pendingHomeAddressConfirmed = true;
  },
  async useHomeOnlyForPendingAddress() {
    if (!pendingHomeAddressServerId || switchingPendingHomeOnly) return;
    pendingHomeAddressError = "";
    switchingPendingHomeOnly = true;
    try {
      await useHomeOnlyAddress(pendingHomeAddressServerId);
      pendingHomeAddressConfirmed = true;
    } catch (error) {
      pendingHomeAddressConfirmed = false;
      pendingHomeAddressError =
        error instanceof Error && error.message.trim()
          ? error.message.trim()
          : tr("wizard.create.homeAddress.serverSilent");
    } finally {
      switchingPendingHomeOnly = false;
    }
  },
  get remoteEnrollmentActive() {
    return remoteEnrollmentActive;
  },
  get remoteEnrollmentFailed() {
    return remoteEnrollmentFailed;
  },
  get remoteEnrollmentMessage() {
    return remoteEnrollmentMessage;
  },
  get connectsOverSsh() {
    return connectsOverSsh;
  },
  get homelabUnreachable() {
    return homelabUnreachable;
  },
  get sshSignInRejected() {
    return sshSignInRejected;
  },
  get lanPin() {
    return lanPin;
  },
  get remoteEnrollmentStepText() {
    return remoteEnrollmentStepText;
  },
  get remoteEnrollmentStep() {
    return remoteEnrollmentStep;
  },
  get remoteEnrollmentProgress() {
    return remoteEnrollmentProgress;
  },
  get pairingTokenExpired() {
    return pairingTokenExpired;
  },
  get waitingRecoveryAvailable() {
    return waitingRecoveryAvailable;
  },
  get overallProgress() {
    return overallProgress;
  },
  get connectionIssue() {
    return connectionIssue;
  },
  maxPollErrors: MAX_POLL_ERRORS,
  reconnect,
  get taskTimeline() {
    return taskTimeline;
  },
  get progressClock() {
    return progressClock;
  },
  get phaseStep() {
    return currentPhaseIndex >= 0
      ? currentPhaseIndex + 1
      : groupStatuses.length;
  },
  get phaseCount() {
    return groupStatuses.length;
  },
  get currentPhaseLabel() {
    return currentPhase?.group.label ?? "";
  },
  get hasStackKitSignIn() {
    return hasStackKitSignIn;
  },
  get hasStackKitIdentityHandoff() {
    return hasStackKitIdentityHandoff;
  },
  get hasVerifiedRuntimeProof() {
    return hasVerifiedRuntimeProof;
  },
  get rolloutJobDetected() {
    return rolloutJobDetected;
  },
  get homelabInstalled() {
    return homelabInstalled;
  },
  get handoffMissingFailure() {
    return handoffMissingFailure;
  },
  get isComplete() {
    return isComplete;
  },
  get failedTask() {
    return failedTask;
  },
  get modernRollout() {
    return modernRollout;
  },
  get modernFailureSentence() {
    return modernFailureSentence;
  },
  get modernOutcome() {
    return modernResult;
  },
  get groupLabels() {
    return groupLabels;
  },
  get hasFailed() {
    return hasFailed;
  },
  get failedTaskId() {
    return failedTaskId;
  },
  get hasManagedLeaseReference() {
    return hasManagedLeaseReference;
  },
  get creationHeaderLabel() {
    return creationHeaderLabel;
  },
  get postLeaseManagedCloudFailure() {
    return postLeaseManagedCloudFailure;
  },
  get stackKitArtifactOrRoutingFailure() {
    return stackKitArtifactOrRoutingFailure;
  },
  get failureRetryDispatch() {
    return failureRetryDispatch;
  },
  get failurePrimaryActionLabel() {
    return failurePrimaryActionLabel;
  },
  get connectRemoteConnectionReady() {
    return connectRemoteConnectionReady;
  },
  get connectRemoteStackKitFailed() {
    return connectRemoteStackKitFailed;
  },
  get failurePrimaryActionDisabled() {
    return failurePrimaryActionDisabled;
  },
  get failurePrimaryActionAvailable() {
    return failurePrimaryActionAvailable;
  },
  get completionTitle() {
    return completionTitle;
  },
  get completionSubtitle() {
    return completionSubtitle;
  },
  get dashboardHref() {
    return dashboardHref;
  },
  get monitoringHref() {
    return monitoringHref;
  },
  get servicesHref() {
    return servicesHref;
  },
  get proofRows() {
    return proofRows;
  },
  get currentTask() {
    return currentTask;
  },
  get currentStepInfo() {
    return currentStepInfo;
  },
  get currentStepMessage() {
    return currentStepMessage;
  },
  get installCommand() {
    return installCommand;
  },
  get connectAddressMissing() {
    return connectAddressMissing;
  },
  /** The active step names the owner's current part instead of a server note. */
  get ownerProgressShown() {
    return Boolean(ownerProgress) && currentTask?.id === APPLY_TASK_ID;
  },
  get installCommandVisible() {
    return installCommandVisible;
  },

  get resumeAvailableLabel() {
    return resumeAvailableLabel;
  },
  ensureRuntimeTaskList,
  replaceTaskListIfShapeChanged,
  syncTaskListForOperation,
  hasFreshGuardHeartbeat,
  selectConnectedServer,
  stopConnectionPolling,
  expireConnectedServerWithoutFreshHeartbeat,
  pollGuardConnection,
  startConnectionPolling,
  pollJobStatus,
  stopPolling,
  restoreFastPolling,
  startJobStream,
  recoverPairingCommand,
  rolloutAnalyticsInput,
  captureRolloutResultOnce,
  captureRolloutEvent,
  captureCreationFailure,
  copyToClipboard,
  copyErrorDetails,
  applyJobResult,
  adoptActiveWizardRun,
  resetCreationState,
  mount,
  unmount,
  goToStack,
  retryFromStart,
  handleFailurePrimaryAction,
  askCompanionAboutFailure,
  askCompanionAboutDegraded,
  repairDegradedComponent,
  get degradedCompletion() {
    return degradedCompletion;
  },
  get degradedComponents() {
    return degradedComponents;
  },
  get companionAvailable() {
    return companion.available;
  },
  get viewContext() {
    return viewContext;
  },
  get failureHandoverContext() {
    return failureHandoverContext;
  },
  retryStackLifecycle,
  resetTasksForRolloutRetry,
  retryStackKitRollout,
  resumeOverdueManagedRuntime,
  retryRemoteSSHEnrollment,
  continueWithAcceptedRollout,
  copyToken,
  toggleAllCommands,
  runtimeTaskIds,
  CONNECTION_POLL_INTERVAL,
  GUARD_HEARTBEAT_FRESH_MS,
  GUARD_HEARTBEAT_FUTURE_SKEW_MS,
  MAX_POLL_ERRORS,
  BASE_POLL_INTERVAL,
  SSE_SAFETY_POLL_INTERVAL,
  capturedCreationFailureJobIds,
  capturedRolloutResultKeys,
};
