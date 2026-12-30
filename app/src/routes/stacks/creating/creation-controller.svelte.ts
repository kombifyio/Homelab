import { companion } from "#lib/companion/ask.svelte.js";
import {
  adoptActiveWizardRun,
  applyJobResult,
  ensureRuntimeTaskList,
  replaceTaskListIfShapeChanged,
  syncTaskListForOperation,
} from "./controller/adoption.js";
import {
  askCompanionAboutDegraded,
  askCompanionAboutFailure,
  continueWithAcceptedRollout,
  copyErrorDetails,
  copyToClipboard,
  copyToken,
  goToStack,
  handleFailurePrimaryAction,
  onPendingHomeAddressConfirmed,
  resumeOverdueManagedRuntime,
  retryFromStart,
  retryRemoteSSHEnrollment,
  retryStackKitRollout,
  retryStackLifecycle,
  setPendingHomeAddressEmail,
  toggleAllCommands,
  useHomeOnlyForPendingAddress,
} from "./controller/actions.js";
import {
  captureCreationFailure,
  capturedCreationFailureJobIds,
  capturedRolloutResultKeys,
  captureRolloutEvent,
  captureRolloutResultOnce,
  rolloutAnalyticsInput,
} from "./controller/analytics.js";
import { derived } from "./controller/derived.svelte.js";
import {
  expireConnectedServerWithoutFreshHeartbeat,
  hasFreshGuardHeartbeat,
  pollGuardConnection,
  recoverPairingCommand,
  selectConnectedServer,
  startConnectionPolling,
  stopConnectionPolling,
} from "./controller/pairing.js";
import {
  mount,
  reconnect,
  resetCreationState,
  unmount,
} from "./controller/lifecycle.js";
import {
  pollJobStatus,
  restoreFastPolling,
  startJobStream,
  stopPolling,
} from "./controller/polling.js";
import { repairDegradedComponent } from "./controller/repair.js";
import { state } from "./controller/state.svelte.js";
import { resetTasksForRolloutRetry } from "./controller/timeline.js";
import {
  BASE_POLL_INTERVAL,
  CONNECTION_POLL_INTERVAL,
  GUARD_HEARTBEAT_FRESH_MS,
  GUARD_HEARTBEAT_FUTURE_SKEW_MS,
  MAX_POLL_ERRORS,
  runtimeTaskIds,
  SSE_SAFETY_POLL_INTERVAL,
} from "./controller/types.js";

export type { DegradedComponentView } from "./controller/types.js";

export const creation = {
  get stackName() {
    return state.stackName;
  },
  set stackName(value: typeof state.stackName) {
    state.stackName = value;
  },
  get stackId() {
    return state.stackId;
  },
  set stackId(value: typeof state.stackId) {
    state.stackId = value;
  },
  get jobId() {
    return state.jobId;
  },
  set jobId(value: typeof state.jobId) {
    state.jobId = value;
  },
  get applianceReceipt() {
    return state.applianceReceipt;
  },
  set applianceReceipt(value: typeof state.applianceReceipt) {
    state.applianceReceipt = value;
  },
  get creationOperation() {
    return state.creationOperation;
  },
  set creationOperation(value: typeof state.creationOperation) {
    state.creationOperation = value;
  },
  get registrationToken() {
    return state.registrationToken;
  },
  set registrationToken(value: typeof state.registrationToken) {
    state.registrationToken = value;
  },
  get stackKitHandoff() {
    return state.stackKitHandoff;
  },
  set stackKitHandoff(value: typeof state.stackKitHandoff) {
    state.stackKitHandoff = value;
  },
  get lease() {
    return state.lease;
  },
  set lease(value: typeof state.lease) {
    state.lease = value;
  },
  get runtimePhase() {
    return state.runtimePhase;
  },
  set runtimePhase(value: typeof state.runtimePhase) {
    state.runtimePhase = value;
  },
  get verificationStatus() {
    return state.verificationStatus;
  },
  set verificationStatus(value: typeof state.verificationStatus) {
    state.verificationStatus = value;
  },
  get runtimeProof() {
    return state.runtimeProof;
  },
  set runtimeProof(value: typeof state.runtimeProof) {
    state.runtimeProof = value;
  },
  get simulationPreviewStatus() {
    return state.simulationPreviewStatus;
  },
  set simulationPreviewStatus(value: typeof state.simulationPreviewStatus) {
    state.simulationPreviewStatus = value;
  },
  get simulationPreviewUrl() {
    return state.simulationPreviewUrl;
  },
  set simulationPreviewUrl(value: typeof state.simulationPreviewUrl) {
    state.simulationPreviewUrl = value;
  },
  get simulationPreviewExpiresAt() {
    return state.simulationPreviewExpiresAt;
  },
  set simulationPreviewExpiresAt(
    value: typeof state.simulationPreviewExpiresAt,
  ) {
    state.simulationPreviewExpiresAt = value;
  },
  get e2eProof() {
    return state.e2eProof;
  },
  set e2eProof(value: typeof state.e2eProof) {
    state.e2eProof = value;
  },
  get tasks() {
    return derived.shownTasks;
  },
  set tasks(value: typeof state.tasks) {
    state.tasks = value;
  },
  get latestJobMessage() {
    return state.latestJobMessage;
  },
  set latestJobMessage(value: typeof state.latestJobMessage) {
    state.latestJobMessage = value;
  },
  get jobState() {
    return state.jobState;
  },
  set jobState(value: typeof state.jobState) {
    state.jobState = value;
  },
  get jobWaitReason() {
    return state.jobWaitReason;
  },
  set jobWaitReason(value: typeof state.jobWaitReason) {
    state.jobWaitReason = value;
  },
  get jobNextResumeAt() {
    return state.jobNextResumeAt;
  },
  set jobNextResumeAt(value: typeof state.jobNextResumeAt) {
    state.jobNextResumeAt = value;
  },
  get jobResumeAvailableAt() {
    return state.jobResumeAvailableAt;
  },
  set jobResumeAvailableAt(value: typeof state.jobResumeAvailableAt) {
    state.jobResumeAvailableAt = value;
  },
  get jobResumeAvailable() {
    return state.jobResumeAvailable;
  },
  set jobResumeAvailable(value: typeof state.jobResumeAvailable) {
    state.jobResumeAvailable = value;
  },
  get pollingInterval() {
    return state.pollingInterval;
  },
  set pollingInterval(value: typeof state.pollingInterval) {
    state.pollingInterval = value;
  },
  get requirements() {
    return state.requirements;
  },
  set requirements(value: typeof state.requirements) {
    state.requirements = value;
  },
  get serverProvisioningMode() {
    return state.serverProvisioningMode;
  },
  set serverProvisioningMode(value: typeof state.serverProvisioningMode) {
    state.serverProvisioningMode = value;
  },
  get remoteServerHost() {
    return state.remoteServerHost;
  },
  set remoteServerHost(value: typeof state.remoteServerHost) {
    state.remoteServerHost = value;
  },
  get remoteServerUser() {
    return state.remoteServerUser;
  },
  set remoteServerUser(value: typeof state.remoteServerUser) {
    state.remoteServerUser = value;
  },
  get remoteServerPort() {
    return state.remoteServerPort;
  },
  set remoteServerPort(value: typeof state.remoteServerPort) {
    state.remoteServerPort = value;
  },
  get serverUrl() {
    return state.serverUrl;
  },
  set serverUrl(value: typeof state.serverUrl) {
    state.serverUrl = value;
  },
  get copiedCommand() {
    return state.copiedCommand;
  },
  set copiedCommand(value: typeof state.copiedCommand) {
    state.copiedCommand = value;
  },
  get copiedErrorDetails() {
    return state.copiedErrorDetails;
  },
  set copiedErrorDetails(value: typeof state.copiedErrorDetails) {
    state.copiedErrorDetails = value;
  },
  get showAllCommands() {
    return state.showAllCommands;
  },
  set showAllCommands(value: typeof state.showAllCommands) {
    state.showAllCommands = value;
  },
  get backendCompleted() {
    return state.backendCompleted;
  },
  set backendCompleted(value: typeof state.backendCompleted) {
    state.backendCompleted = value;
  },
  get jobType() {
    return state.jobType;
  },
  set jobType(value: typeof state.jobType) {
    state.jobType = value;
  },
  get pairingTokenExpiresAt() {
    return state.pairingTokenExpiresAt;
  },
  set pairingTokenExpiresAt(value: typeof state.pairingTokenExpiresAt) {
    state.pairingTokenExpiresAt = value;
  },
  get pairingStartedAt() {
    return state.pairingStartedAt;
  },
  set pairingStartedAt(value: typeof state.pairingStartedAt) {
    state.pairingStartedAt = value;
  },
  get expectedDeviceName() {
    return state.expectedDeviceName;
  },
  set expectedDeviceName(value: typeof state.expectedDeviceName) {
    state.expectedDeviceName = value;
  },
  get existingServerIds() {
    return state.existingServerIds;
  },
  set existingServerIds(value: typeof state.existingServerIds) {
    state.existingServerIds = value;
  },
  get existingServerBaselineKnown() {
    return state.existingServerBaselineKnown;
  },
  set existingServerBaselineKnown(
    value: typeof state.existingServerBaselineKnown,
  ) {
    state.existingServerBaselineKnown = value;
  },
  get connectedServer() {
    return state.connectedServer;
  },
  set connectedServer(value: typeof state.connectedServer) {
    state.connectedServer = value;
  },
  get connectionPollError() {
    return state.connectionPollError;
  },
  set connectionPollError(value: typeof state.connectionPollError) {
    state.connectionPollError = value;
  },
  get connectionPollingInProgress() {
    return state.connectionPollingInProgress;
  },
  set connectionPollingInProgress(
    value: typeof state.connectionPollingInProgress,
  ) {
    state.connectionPollingInProgress = value;
  },
  get connectionPollingInterval() {
    return state.connectionPollingInterval;
  },
  set connectionPollingInterval(value: typeof state.connectionPollingInterval) {
    state.connectionPollingInterval = value;
  },
  get connectionClock() {
    return state.connectionClock;
  },
  set connectionClock(value: typeof state.connectionClock) {
    state.connectionClock = value;
  },
  get ownerSeedExpected() {
    return state.ownerSeedExpected;
  },
  set ownerSeedExpected(value: typeof state.ownerSeedExpected) {
    state.ownerSeedExpected = value;
  },
  get ownerSeedSummary() {
    return state.ownerSeedSummary;
  },
  set ownerSeedSummary(value: typeof state.ownerSeedSummary) {
    state.ownerSeedSummary = value;
  },
  get pollErrorCount() {
    return state.pollErrorCount;
  },
  set pollErrorCount(value: typeof state.pollErrorCount) {
    state.pollErrorCount = value;
  },
  get pairingJobId() {
    return state.pairingJobId;
  },
  set pairingJobId(value: typeof state.pairingJobId) {
    state.pairingJobId = value;
  },
  get pairingTokenIssued() {
    return state.pairingTokenIssued;
  },
  set pairingTokenIssued(value: typeof state.pairingTokenIssued) {
    state.pairingTokenIssued = value;
  },
  get pairingRecoveryBusy() {
    return state.pairingRecoveryBusy;
  },
  set pairingRecoveryBusy(value: typeof state.pairingRecoveryBusy) {
    state.pairingRecoveryBusy = value;
  },
  get pairingRecoveryError() {
    return state.pairingRecoveryError;
  },
  set pairingRecoveryError(value: typeof state.pairingRecoveryError) {
    state.pairingRecoveryError = value;
  },
  get jobStreamClose() {
    return state.jobStreamClose;
  },
  set jobStreamClose(value: typeof state.jobStreamClose) {
    state.jobStreamClose = value;
  },
  get sseActive() {
    return state.sseActive;
  },
  set sseActive(value: typeof state.sseActive) {
    state.sseActive = value;
  },
  get pageDestroyed() {
    return state.pageDestroyed;
  },
  set pageDestroyed(value: typeof state.pageDestroyed) {
    state.pageDestroyed = value;
  },
  get pollingInProgress() {
    return state.pollingInProgress;
  },
  set pollingInProgress(value: typeof state.pollingInProgress) {
    state.pollingInProgress = value;
  },
  get retryingRollout() {
    return state.retryingRollout;
  },
  set retryingRollout(value: typeof state.retryingRollout) {
    state.retryingRollout = value;
  },
  get retryError() {
    return state.retryError;
  },
  set retryError(value: typeof state.retryError) {
    state.retryError = value;
  },
  get jobRetryable() {
    return state.jobRetryable;
  },
  set jobRetryable(value: typeof state.jobRetryable) {
    state.jobRetryable = value;
  },
  get initError() {
    return state.initError;
  },
  set initError(value: typeof state.initError) {
    state.initError = value;
  },
  get showInstallCommand() {
    return derived.showInstallCommand;
  },
  get oneLinerPreviewRequired() {
    return derived.oneLinerPreviewRequired;
  },
  get waitingForProviderProvision() {
    return derived.waitingForProviderProvision;
  },
  get waitingForManagedRuntime() {
    return derived.waitingForManagedRuntime;
  },
  get nextResumeLabel() {
    return derived.nextResumeLabel;
  },
  get agentPairingRequired() {
    return derived.agentPairingRequired;
  },
  get agentPairingWaiting() {
    return derived.agentPairingWaiting;
  },
  get awaitingHomeAddress() {
    return derived.awaitingHomeAddress;
  },
  get pendingHomeAddressServerId() {
    return state.pendingHomeAddressServerId;
  },
  get pendingHomeAddressEmail() {
    return state.pendingHomeAddressEmail;
  },
  get pendingHomeAddressError() {
    return state.pendingHomeAddressError;
  },
  get switchingPendingHomeOnly() {
    return state.switchingPendingHomeOnly;
  },
  setPendingHomeAddressEmail,
  onPendingHomeAddressConfirmed,
  useHomeOnlyForPendingAddress,
  get remoteEnrollmentActive() {
    return derived.remoteEnrollmentActive;
  },
  get remoteEnrollmentFailed() {
    return state.remoteEnrollmentFailed;
  },
  get remoteEnrollmentMessage() {
    return state.remoteEnrollmentMessage;
  },
  get connectsOverSsh() {
    return derived.connectsOverSsh;
  },
  get homelabUnreachable() {
    return state.homelabUnreachable;
  },
  get sshSignInRejected() {
    return state.sshSignInRejected;
  },
  get lanPin() {
    return derived.lanPin;
  },
  get remoteEnrollmentStepText() {
    return derived.remoteEnrollmentStepText;
  },
  get remoteEnrollmentStep() {
    return state.remoteEnrollmentStep;
  },
  get remoteEnrollmentProgress() {
    return state.remoteEnrollmentProgress;
  },
  get pairingTokenExpired() {
    return derived.pairingTokenExpired;
  },
  get waitingRecoveryAvailable() {
    return derived.waitingRecoveryAvailable;
  },
  get overallProgress() {
    return derived.overallProgress;
  },
  get connectionIssue() {
    return state.connectionIssue;
  },
  maxPollErrors: MAX_POLL_ERRORS,
  reconnect,
  get taskTimeline() {
    return derived.taskTimeline;
  },
  get progressClock() {
    return state.progressClock;
  },
  get phaseStep() {
    return derived.phaseStep;
  },
  get phaseCount() {
    return derived.phaseCount;
  },
  get currentPhaseLabel() {
    return derived.currentPhaseLabel;
  },
  get hasStackKitSignIn() {
    return derived.hasStackKitSignIn;
  },
  get hasStackKitIdentityHandoff() {
    return derived.hasStackKitIdentityHandoff;
  },
  get hasVerifiedRuntimeProof() {
    return derived.hasVerifiedRuntimeProof;
  },
  get rolloutJobDetected() {
    return derived.rolloutJobDetected;
  },
  get homelabInstalled() {
    return derived.homelabInstalled;
  },
  get handoffMissingFailure() {
    return derived.handoffMissingFailure;
  },
  get isComplete() {
    return derived.isComplete;
  },
  get failedTask() {
    return derived.failedTask;
  },
  get modernRollout() {
    return state.modernRollout;
  },
  get firstSetupSentence() {
    return derived.firstSetupSentence;
  },
  get dockerReceipts() {
    return derived.dockerReceipts;
  },
  get modernFailureSentence() {
    return derived.modernFailureSentence;
  },
  get modernOutcome() {
    return derived.modernResult;
  },
  get groupLabels() {
    return derived.groupLabels;
  },
  get hasFailed() {
    return derived.hasFailed;
  },
  get failedTaskId() {
    return derived.failedTaskId;
  },
  get hasManagedLeaseReference() {
    return derived.hasManagedLeaseReference;
  },
  get creationHeaderLabel() {
    return derived.creationHeaderLabel;
  },
  get postLeaseManagedCloudFailure() {
    return derived.postLeaseManagedCloudFailure;
  },
  get stackKitArtifactOrRoutingFailure() {
    return derived.stackKitArtifactOrRoutingFailure;
  },
  get failureRetryDispatch() {
    return derived.failureRetryDispatch;
  },
  get failurePrimaryActionLabel() {
    return derived.failurePrimaryActionLabel;
  },
  get connectRemoteConnectionReady() {
    return derived.connectRemoteConnectionReady;
  },
  get connectRemoteStackKitFailed() {
    return derived.connectRemoteStackKitFailed;
  },
  get failurePrimaryActionDisabled() {
    return derived.failurePrimaryActionDisabled;
  },
  get failurePrimaryActionAvailable() {
    return derived.failurePrimaryActionAvailable;
  },
  get completionTitle() {
    return derived.completionTitle;
  },
  get completionSubtitle() {
    return derived.completionSubtitle;
  },
  get dashboardHref() {
    return derived.dashboardHref;
  },
  get monitoringHref() {
    return derived.monitoringHref;
  },
  get servicesHref() {
    return derived.servicesHref;
  },
  get proofRows() {
    return derived.proofRows;
  },
  get currentTask() {
    return derived.currentTask;
  },
  get currentStepInfo() {
    return derived.currentStepInfo;
  },
  get currentStepMessage() {
    return derived.currentStepMessage;
  },
  get installCommand() {
    return derived.installCommand;
  },
  get connectAddressMissing() {
    return state.connectAddressMissing;
  },
  /** The active step names the owner's current part instead of a server note. */
  get ownerProgressShown() {
    return derived.ownerProgressShown;
  },
  get installCommandVisible() {
    return derived.installCommandVisible;
  },
  get resumeAvailableLabel() {
    return derived.resumeAvailableLabel;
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
    return state.degradedCompletion;
  },
  get degradedComponents() {
    return derived.degradedComponents;
  },
  get companionAvailable() {
    return companion.available;
  },
  get viewContext() {
    return derived.viewContext;
  },
  get failureHandoverContext() {
    return derived.failureHandoverContext;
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
