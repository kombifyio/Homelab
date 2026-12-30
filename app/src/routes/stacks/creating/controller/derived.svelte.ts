import {
  dockerReceiptViews,
  firstSetupChangedText,
  firstSetupReasonText,
} from "#lib/adoption/first-setup.svelte.js";
import { tr } from "#lib/i18n.svelte.js";
import { retryDispatchFor } from "#lib/support/server-outcome.js";
import type {
  ErrorAiHandoverContext,
  ErrorAiOperationContext,
} from "#lib/support/error-handover.js";
import type { ViewContextDetails } from "#lib/view-context.js";
import { requiresGuardConnection } from "#lib/wizard/rollout-continuation.js";
import {
  computeGroupStatuses,
  computeOverallProgress,
  generateInstallerConnectCommand,
  isPostLeaseRuntimeTask,
  isStackKitArtifactOrRoutingTask,
  stampTaskTimeline,
  STEP_DETAILS,
  type OwnerProgress,
  type Task,
  type TaskTimeline,
} from "#lib/wizard/index.js";
import { APPLY_TASK_ID } from "#lib/wizard/rollout-progress.js";
import {
  modernFailureHelp,
  modernFailureServerIds,
  modernFailureText,
  modernInstallLabel,
  modernOutcome,
  withModernFailure,
} from "#lib/wizard/modern-rollout.js";
import {
  effectiveRepairStatus,
  formatNextResumeAt,
} from "../creation-results.js";
import {
  buildFailureHandoverContext,
  buildOperationContext,
  buildViewContext,
} from "./companion.js";
import { state } from "./state.svelte.js";
import type { DegradedComponentView } from "./types.js";

class CreationDerived {
  modernFailureSentence: string = $derived.by(() => {
    if (!state.modernLinkFailure) return "";
    const ids = modernFailureServerIds(
      state.modernLinkFailure,
      state.modernRollout,
    );
    const names = ids.map((id) => state.modernServerNames[id] ?? "");
    if (names.length === 0 || names.some((name) => !name)) return "";
    return modernFailureText(state.modernLinkFailure, names);
  });

  dockerReceipts = $derived(
    dockerReceiptViews(
      state.dockerReceipts,
      // A reason without a text here still leaves the server uncertain.
      Boolean(state.firstSetupRefusal),
      state.firstSetupChanged,
      state.modernServerNames,
    ),
  );

  firstSetupSentence: string = $derived.by(() => {
    const reason = firstSetupReasonText(state.firstSetupRefusal);
    return (
      reason && `${reason} ${firstSetupChangedText(state.firstSetupChanged)}`
    );
  });

  // What is left after a verified Modern rollout, and the kit's own name for
  // its install step.
  modernResult = $derived(modernOutcome(state.modernRollout));
  groupLabels = $derived<Partial<Record<string, string>>>(
    state.modernRollout
      ? { rollout: modernInstallLabel(state.modernRollout) }
      : {},
  );

  awaitingHomeAddress: boolean = $derived(
    state.runtimePhase === "awaiting_home_address" &&
      Boolean(state.pendingHomeAddressServerId) &&
      !state.pendingHomeAddressConfirmed,
  );

  lanPin: string = $derived(
    state.lanBridge && state.lanBridge.url === state.serverUrl
      ? state.lanBridge.pin
      : "",
  );

  showInstallCommand: boolean = $derived(
    state.serverProvisioningMode === "install-command" ||
      state.serverProvisioningMode === "legacy",
  );
  oneLinerPreviewRequired: boolean = $derived(
    state.serverProvisioningMode === "install-command",
  );

  waitingForProviderProvision: boolean = $derived(
    state.jobState === "waiting" &&
      state.jobWaitReason === "waiting_provider_provision",
  );
  waitingForManagedRuntime: boolean = $derived(
    state.jobState === "waiting" &&
      (state.jobWaitReason === "waiting_enrollment" ||
        state.jobWaitReason === "waiting_canonical_guard" ||
        this.waitingForProviderProvision),
  );
  nextResumeLabel: string = $derived(formatNextResumeAt(state.jobNextResumeAt));
  resumeAvailableLabel: string = $derived(
    formatNextResumeAt(state.jobResumeAvailableAt),
  );

  agentPairingRequired: boolean = $derived(
    requiresGuardConnection(
      state.creationOperation,
      state.serverProvisioningMode,
    ),
  );
  agentPairingWaiting: boolean = $derived(
    this.agentPairingRequired &&
      state.backendCompleted &&
      !state.connectedServer,
  );

  remoteEnrollmentActive: boolean = $derived(
    state.serverProvisioningMode === "connect-remote" &&
      this.agentPairingRequired &&
      !state.connectedServer &&
      Boolean(state.pairingJobId) &&
      !state.remoteEnrollmentFailed &&
      state.remoteEnrollmentState !== "completed" &&
      state.remoteEnrollmentState !== "success" &&
      state.remoteEnrollmentState !== "failed" &&
      state.remoteEnrollmentState !== "error",
  );
  remoteEnrollmentSucceeded: boolean = $derived(
    state.remoteEnrollmentState === "completed" ||
      state.remoteEnrollmentState === "success",
  );
  // Homelab connects to the person's server itself: no command to run anywhere.
  connectsOverSsh: boolean = $derived(
    state.serverProvisioningMode === "connect-remote",
  );

  pairingTokenExpired: boolean = $derived(
    Boolean(state.pairingTokenExpiresAt) &&
      Date.parse(state.pairingTokenExpiresAt) <= state.connectionClock,
  );

  // The job reports its steps in English for the log; the page names them itself.
  remoteEnrollmentStepText: string = $derived(
    state.remoteEnrollmentStep === "remote_ssh_install"
      ? tr("ui.stacksCreatingCreationRunStatus.sshInstalling")
      : state.remoteEnrollmentStep === "remote_ssh_await_registration" ||
          state.remoteEnrollmentStep === "remote_ssh_enrolled"
        ? tr("ui.stacksCreatingCreationRunStatus.sshWaiting")
        : tr("ui.stacksCreatingCreationRunStatus.connectingToYourNodeOver"),
  );

  waitingRecoveryAvailable: boolean = $derived(
    this.waitingForManagedRuntime && state.jobResumeAvailable,
  );

  taskTimeline: TaskTimeline = $derived.by(() => {
    state.taskTimelineMemo = stampTaskTimeline(
      state.tasks,
      state.taskTimelineMemo,
      Date.now(),
    );
    return state.taskTimelineMemo;
  });

  ownerProgress: OwnerProgress | null = $derived(
    state.reportedOwnerProgress?.jobId === state.jobId
      ? state.reportedOwnerProgress.progress
      : null,
  );

  taskProgress: number = $derived.by(() => {
    const computed = computeOverallProgress(
      state.tasks,
      this.taskTimeline,
      state.progressClock,
      this.ownerProgress,
    );
    if (!this.ownerProgress) return computed;
    const held =
      state.shownProgress?.jobId === state.jobId
        ? state.shownProgress.value
        : 0;
    state.shownProgress = {
      jobId: state.jobId,
      value: Math.max(held, computed),
    };
    return state.shownProgress.value;
  });

  overallProgress: number = $derived(
    this.agentPairingRequired
      ? Math.round(
          (this.taskProgress * state.tasks.length +
            (state.connectedServer ? 100 : 0)) /
            (state.tasks.length + 1),
        )
      : this.taskProgress,
  );

  // The failed step of a Modern rollout names its error and first step.
  shownTasks: Task[] = $derived(
    withModernFailure(state.tasks, modernFailureHelp(state.modernLinkFailure)),
  );
  groupStatuses = $derived(
    computeGroupStatuses(this.shownTasks, this.groupLabels),
  );
  currentPhaseIndex: number = $derived(
    this.groupStatuses.findIndex((gs) => gs.status !== "completed"),
  );
  currentPhase = $derived(
    this.currentPhaseIndex >= 0
      ? this.groupStatuses[this.currentPhaseIndex]
      : undefined,
  );

  get phaseStep(): number {
    return this.currentPhaseIndex >= 0
      ? this.currentPhaseIndex + 1
      : this.groupStatuses.length;
  }

  get phaseCount(): number {
    return this.groupStatuses.length;
  }

  get currentPhaseLabel(): string {
    return this.currentPhase?.group.label ?? "";
  }

  // The account and the address a person needs to sign in. Recovery is set up
  // afterwards in the sign-in section, so its absence is not a missing hand-off.
  hasStackKitSignIn: boolean = $derived(
    Boolean(
      state.stackKitHandoff?.ownerUsername &&
      state.stackKitHandoff?.loginGatewayUrl,
    ),
  );
  hasStackKitIdentityHandoff: boolean = $derived(
    this.hasStackKitSignIn &&
      Boolean(
        state.stackKitHandoff?.recoveryRefPresent ||
        state.stackKitHandoff?.recoveryHashPresent,
      ),
  );
  hasVerifiedRuntimeProof: boolean = $derived(
    state.runtimePhase === "verified" &&
      state.verificationStatus === "verified" &&
      Boolean(state.e2eProof),
  );
  // A create/provision job can finish before a StackKit rollout has begun.
  rolloutJobDetected: boolean = $derived(
    state.jobType === "deploy" ||
      state.runtimePhase === "deployed" ||
      state.runtimePhase === "verified",
  );
  // The finished job was the setup of the homelab itself, on whichever server:
  // nothing is left to review or to start.
  homelabInstalled: boolean = $derived(
    state.backendCompleted &&
      state.creationOperation === "stack" &&
      this.rolloutJobDetected &&
      !state.degradedCompletion,
  );
  // Installation and identity activation are separate real outcomes. The
  // completion screen reads the current identity status from its owner API;
  // legacy metadata is not a substitute for an enrolled passkey.
  handoffMissingFailure: boolean = $derived(
    state.backendCompleted &&
      state.creationOperation === "stack" &&
      state.serverProvisioningMode === "kombify-cloud" &&
      !this.hasVerifiedRuntimeProof &&
      !state.degradedCompletion,
  );

  degradedComponents: DegradedComponentView[] = $derived(
    (state.degradedCompletion?.components ?? []).map((component) => {
      const tracker = state.repairTrackers[component.component];
      const tracked =
        tracker &&
        tracker.status !== "requesting" &&
        tracker.status !== "denied"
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

  isComplete: boolean = $derived(
    state.backendCompleted &&
      state.tasks.every((t) => t.status === "completed") &&
      !this.handoffMissingFailure &&
      (!this.agentPairingRequired || Boolean(state.connectedServer)),
  );
  failedTask: Task | undefined = $derived(
    this.shownTasks.find((t) => t.status === "failed"),
  );
  hasFailed: boolean = $derived(
    state.tasks.some((t) => t.status === "failed") ||
      this.handoffMissingFailure,
  );
  failedTaskId: string = $derived(this.failedTask?.id || "");
  hasManagedLeaseReference: boolean = $derived(Boolean(state.lease?.id));
  creationHeaderLabel: string = $derived(
    state.creationOperation === "add-server"
      ? tr("ui.stacksCreatingCreation-controller.additionalNode")
      : state.creationOperation === "add-use-case"
        ? tr("layout.addUseCases.title")
        : state.stackName ||
          tr("ui.stacksCreatingCreation-controller.creatingStackKitDeployment"),
  );
  postLeaseManagedCloudFailure: boolean = $derived(
    state.creationOperation === "stack" &&
      state.serverProvisioningMode === "kombify-cloud" &&
      Boolean(state.stackId) &&
      this.hasManagedLeaseReference &&
      isPostLeaseRuntimeTask(this.failedTaskId),
  );
  stackKitArtifactOrRoutingFailure: boolean = $derived(
    this.postLeaseManagedCloudFailure &&
      isStackKitArtifactOrRoutingTask(this.failedTaskId),
  );
  modernRolloutRetry: boolean = $derived(
    Boolean(
      state.modernRollout || state.modernLinkFailure || state.firstSetupModern,
    ),
  );
  failureRetryDispatch = $derived(
    retryDispatchFor(
      {
        job_id: state.jobId,
        type: state.jobType,
        lease_id: state.lease?.id,
        retryable: state.jobRetryable,
      },
      { modern: this.modernRolloutRetry },
    ),
  );
  connectRemoteConnectionReady: boolean = $derived(
    state.serverProvisioningMode === "connect-remote" &&
      (Boolean(state.connectedServer) || this.remoteEnrollmentSucceeded),
  );
  connectRemoteStackKitFailed: boolean = $derived(
    state.serverProvisioningMode === "connect-remote" &&
      this.hasFailed &&
      this.connectRemoteConnectionReady &&
      !state.remoteEnrollmentFailed,
  );
  failurePrimaryActionLabel: string = $derived(
    state.retryingRollout
      ? tr("ui.stacksCreatingCreation-controller.retrying")
      : this.connectRemoteStackKitFailed && this.failureRetryDispatch
        ? this.failureRetryDispatch.kind === "rollout"
          ? tr(
              "ui.stacksCreatingCreation-controller.continueStackKitRolloutOnConnected",
            )
          : this.failureRetryDispatch.kind === "deploy"
            ? tr(
                "ui.stacksCreatingCreation-controller.continueStackKitDeploymentOnConnected",
              )
            : tr(
                "ui.stacksCreatingCreation-controller.continueStackKitOnConnectedNode",
              )
        : this.failureRetryDispatch?.kind === "rollout"
          ? tr("ui.stacksCreatingCreation-controller.retryRollout")
          : this.failureRetryDispatch?.kind === "deploy"
            ? tr("ui.stacksCreatingCreation-controller.retryDeployment")
            : this.failureRetryDispatch?.kind === "provision"
              ? tr("ui.stacksCreatingCreation-controller.retryServerRequest")
              : tr("ui.login.tryAgain"),
  );
  failurePrimaryActionDisabled: boolean = $derived(state.retryingRollout);
  failurePrimaryActionAvailable: boolean = $derived(
    state.jobRetryable !== false,
  );

  // A verified Modern rollout says what is really left: the passkey at home,
  // or nothing.
  modernCompletionTitle: string = $derived(
    this.modernResult === "passkey"
      ? tr("stack.link.done.passkeyTitle")
      : this.modernResult === "done"
        ? tr("creation.next.openHeadline")
        : "",
  );
  modernCompletionSubtitle: string = $derived(
    this.modernResult === "passkey"
      ? tr("stack.link.done.passkeyStatus")
      : this.modernResult === "done"
        ? tr("stack.link.done.status")
        : "",
  );
  kitCompletionTitle: string = $derived(
    state.degradedCompletion
      ? state.degradedCompletion.components.length > 1
        ? tr("ui.stacksCreatingCreationDegraded.titleMany", {
            count: state.degradedCompletion.components.length,
          })
        : tr("ui.stacksCreatingCreationDegraded.titleOne")
      : state.creationOperation === "add-server"
        ? this.agentPairingRequired
          ? tr("ui.stacksCreatingCreation-controller.nodeConnected")
          : state.serverProvisioningMode === "kombify-cloud"
            ? tr("ui.stacksCreatingCreationLease.managedNodeRequested")
            : tr("ui.stacksCreatingCreation-controller.nodeRegistrationReady")
        : state.serverProvisioningMode === "hypervisor"
          ? tr("wizard.server.hypervisor.connected")
          : state.serverProvisioningMode === "kombify-cloud" ||
              this.homelabInstalled
            ? tr("wizard.identity.installationComplete")
            : state.serverProvisioningMode === "connect-remote"
              ? tr("ui.stacksCreatingCreation-controller.configurationPrepared")
              : tr("ui.stacksCreatingCreation-controller.nodeConnectionReady"),
  );
  kitCompletionSubtitle: string = $derived(
    state.degradedCompletion
      ? tr("ui.stacksCreatingCreationDegraded.subtitle")
      : state.creationOperation === "add-server"
        ? this.agentPairingRequired
          ? tr(
              "ui.stacksCreatingCreation-controller.reportedAFreshGuardHeartbeat",
              {
                name:
                  state.connectedServer?.name ||
                  tr("ui.creationController.theAdditionalNode"),
              },
            )
          : state.serverProvisioningMode === "kombify-cloud"
            ? tr(
                "ui.stacksCreatingCreation-controller.kombifyRequestedTheAdditionalManaged",
              )
            : tr(
                "ui.stacksCreatingCreation-controller.theAdditionalNodeRegistrationIs",
              )
        : state.serverProvisioningMode === "kombify-cloud"
          ? tr("wizard.identity.installationDescription")
          : this.homelabInstalled
            ? tr("creation.next.installedStatus")
            : state.serverProvisioningMode === "connect-remote"
              ? tr(
                  "ui.stacksCreatingCreation-controller.yourRemoteNodeConfigurationIs",
                )
              : state.serverProvisioningMode === "hypervisor"
                ? tr("wizard.server.hypervisor.connectedDetail")
                : tr(
                    "ui.stacksCreatingCreation-controller.connectYourNodeToContinue",
                  ),
  );
  // A degraded completion keeps its own guidance: a component that did not
  // finish is something left to do.
  completionTitle: string = $derived(
    state.degradedCompletion
      ? this.kitCompletionTitle
      : this.modernCompletionTitle || this.kitCompletionTitle,
  );
  completionSubtitle: string = $derived(
    state.degradedCompletion
      ? this.kitCompletionSubtitle
      : this.modernCompletionSubtitle || this.kitCompletionSubtitle,
  );

  dashboardHref: () => string = $derived(() => {
    const params = this.homelabInstalled ? [] : ["phase=review"];
    if (state.stackId) {
      params.unshift(`stack=${encodeURIComponent(state.stackId)}`);
    }
    return `/dashboard?${params.join("&")}`;
  });
  monitoringHref: () => string = $derived(() => {
    const params = ["focus=servers"];
    if (state.stackId) {
      params.unshift(`stack_id=${encodeURIComponent(state.stackId)}`);
    }
    return `/monitoring?${params.join("&")}`;
  });
  servicesHref: () => string = $derived(() => {
    return state.stackId
      ? `/services?kit_deployment_id=${encodeURIComponent(state.stackId)}`
      : "/services";
  });

  proofRows = $derived(
    (
      [
        [
          "simulation",
          tr("ui.stacksCreatingCreation-controller.simulationGate"),
        ],
        ["rollout", tr("ui.stacksCreatingCreation-controller.stackkitRollout")],
        [
          "verification",
          tr("ui.stacksCreatingCreation-controller.serviceVerification"),
        ],
        ["restore", tr("ui.stacksCreatingCreation-controller.restoreDrill")],
      ] as const
    )
      .map(([key, label]) => ({
        key,
        label,
        status: state.runtimeProof[key]?.status || "missing",
        action: state.runtimeProof[key]?.action,
      }))
      .filter((row) => row.status !== "missing" || state.backendCompleted),
  );

  // Current step info for the active phase of the progress reel
  currentTask: Task | undefined = $derived(
    state.tasks.find((t) => t.status === "running") ??
      state.tasks.find((t) => t.status === "pending"),
  );
  currentStepInfo = $derived(
    this.currentTask ? STEP_DETAILS[this.currentTask.id] : null,
  );
  currentStepMessage: string = $derived(
    this.currentTask?.message || state.latestJobMessage || "",
  );

  // Pairing authority stays in Homelab; the command never contains the capability.
  // The server of a new Homelab has nothing of kombify yet, in kombify Cloud too:
  // `stackkit connect` is no command there. The installer brings what it needs.
  installerConnects: boolean = $derived(
    Boolean(this.lanPin) || Boolean(state.registryConnectCommand),
  );
  installCommand: string = $derived(
    this.installerConnects
      ? generateInstallerConnectCommand(
          state.serverUrl,
          this.lanPin,
          state.binaryPin,
        )
      : state.registryConnectCommand,
  );
  // The command the person runs on their own server is the next step of a
  // finished creation: shown once there is one and no Guard pairing replaces it.
  installCommandVisible: boolean = $derived(
    this.showInstallCommand &&
      Boolean(state.registrationToken) &&
      !this.agentPairingRequired,
  );

  get ownerProgressShown(): boolean {
    return (
      Boolean(this.ownerProgress) && this.currentTask?.id === APPLY_TASK_ID
    );
  }

  viewContext: ViewContextDetails = $derived.by(() =>
    buildViewContext({
      degradedCompletion: state.degradedCompletion,
      isComplete: this.isComplete,
      hasFailed: this.hasFailed,
      jobState: state.jobState,
      stackId: state.stackId,
      stackName: state.stackName,
      jobType: state.jobType,
      operation: getOperationContext(),
    }),
  );

  failureHandoverContext: ErrorAiHandoverContext | null = $derived.by(() =>
    buildFailureHandoverContext({
      failedTask: this.failedTask,
      handoffMissingFailure: this.handoffMissingFailure,
      failedTaskId: this.failedTaskId,
      stackId: state.stackId,
      stackName: state.stackName,
      jobRetryable: state.jobRetryable,
      operation: getOperationContext(),
      operationRefs: state.operationRefs,
    }),
  );
}

export const derived = new CreationDerived();

export function getOperationContext(): ErrorAiOperationContext {
  return buildOperationContext({
    degradedCompletion: state.degradedCompletion,
    jobId: state.jobId,
    stackId: state.stackId,
    leaseId: state.lease?.id,
    operationRefs: state.operationRefs,
    connectedServerId: state.connectedServer?.id,
    failedTaskId: derived.failedTaskId,
    degradedComponents: derived.degradedComponents,
  });
}
