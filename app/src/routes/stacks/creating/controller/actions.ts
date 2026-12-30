import {
  deployWithFirstSetupApproval,
  retryRolloutWithFirstSetupApproval,
} from "#lib/adoption/first-setup.svelte.js";
import { tr } from "#lib/i18n.svelte.js";
import { goto } from "$app/navigation";
import { sanitizeSensitiveText } from "#lib/security/sensitive-data.js";
import { useHomeOnlyAddress } from "#lib/api/server-home-address.js";
import {
  provisionStack,
  resumeRemoteEnrollment,
  resumeStackEnrollment,
  type StackJobAcceptedResponse,
} from "#lib/api/stacks.js";
import { NEW_SERVER_CREATION_HREF } from "#lib/server-links.js";
import {
  clearJoinWizardIdempotencyKeys,
  clearStackLifecycleRetryIdempotencyKey,
  mintStackLifecycleRetryIdempotencyKey,
} from "#lib/wizard/idempotency-keys.js";
import { applyPlannedServerTarget } from "./adoption.js";
import {
  askCompanionForDegraded,
  askCompanionForFailure,
} from "./companion.js";
import { derived, getOperationContext } from "./derived.svelte.js";
import { beginJobTracking, pollJobStatus, stopPolling } from "./polling.js";
import { resetDegradedCompletion } from "./repair.js";
import { resetFirstSetupOutcome, state } from "./state.svelte.js";
import { resetTasksForRolloutRetry } from "./timeline.js";
import { BASE_POLL_INTERVAL } from "./types.js";

export async function copyToClipboard(
  text: string,
  id?: string,
): Promise<void> {
  const commandId = id || "main";
  try {
    await navigator.clipboard.writeText(text);
    state.copiedCommand = commandId;
  } catch {
    state.copiedCommand = `error:${commandId}`;
  }
  setTimeout(() => (state.copiedCommand = null), 2000);
}

export function copyErrorDetails(): void {
  const details = derived.failedTask?.errorDetails;
  if (!details) return;
  void navigator.clipboard
    .writeText(details)
    .then(() => {
      state.copiedErrorDetails = true;
      setTimeout(() => (state.copiedErrorDetails = false), 2000);
    })
    .catch(() => {
      state.copiedErrorDetails = false;
    });
}

export function copyToken(): void {
  void navigator.clipboard.writeText(state.registrationToken);
}

export function toggleAllCommands(): void {
  state.showAllCommands = !state.showAllCommands;
}

export function setPendingHomeAddressEmail(email: string): void {
  state.pendingHomeAddressEmail = email;
  state.pendingHomeAddressError = "";
}

export function onPendingHomeAddressConfirmed(): void {
  state.pendingHomeAddressError = "";
  state.pendingHomeAddressConfirmed = true;
}

export async function useHomeOnlyForPendingAddress(): Promise<void> {
  if (!state.pendingHomeAddressServerId || state.switchingPendingHomeOnly) {
    return;
  }
  state.pendingHomeAddressError = "";
  state.switchingPendingHomeOnly = true;
  try {
    await useHomeOnlyAddress(state.pendingHomeAddressServerId);
    state.pendingHomeAddressConfirmed = true;
  } catch (error) {
    state.pendingHomeAddressConfirmed = false;
    state.pendingHomeAddressError =
      error instanceof Error && error.message.trim()
        ? error.message.trim()
        : tr("wizard.create.homeAddress.serverSilent");
  } finally {
    state.switchingPendingHomeOnly = false;
  }
}

export function goToStack(): void {
  const params = new URLSearchParams();
  if (state.stackId) params.set("stack", state.stackId);
  if (!derived.modernResult && !derived.homelabInstalled) {
    params.set("phase", "review");
  }
  void goto(`/dashboard?${params.toString()}`);
}

export function askCompanionAboutFailure(): void {
  askCompanionForFailure(derived.failedTask, getOperationContext());
}

export function askCompanionAboutDegraded(): void {
  askCompanionForDegraded(
    state.degradedCompletion,
    derived.creationHeaderLabel,
    derived.degradedComponents,
    getOperationContext(),
  );
}

export function retryFromStart(): void {
  if (state.stackId) {
    clearJoinWizardIdempotencyKeys(state.stackId);
  }
  const flow = {
    "add-server": "servers",
    "add-use-case": "use-cases",
  } as const;
  void goto(
    state.creationOperation !== "stack" && state.stackId
      ? `/stacks/${encodeURIComponent(state.stackId)}/${flow[state.creationOperation]}/new`
      : NEW_SERVER_CREATION_HREF,
  );
}

export async function continueWithAcceptedRollout(
  response: StackJobAcceptedResponse,
  message: string,
): Promise<void> {
  if (!response.job_id) {
    throw new Error(
      tr("ui.stacksCreatingCreation-controller.rolloutRecoveryDidNotReturn"),
    );
  }
  stopPolling();
  state.jobId = response.job_id;
  state.backendCompleted = false;
  resetFirstSetupOutcome();
  resetDegradedCompletion();
  state.pollErrorCount = 0;
  state.pollingInProgress = false;
  state.jobState = "";
  state.jobRetryable = undefined;
  state.jobWaitReason = "";
  state.jobNextResumeAt = "";
  state.jobResumeAvailableAt = "";
  state.jobResumeAvailable = false;
  state.latestJobMessage = message;
  state.tasks = resetTasksForRolloutRetry();

  const params = new URLSearchParams();
  params.set("job_id", state.jobId);
  params.set("stack_id", state.stackId);
  if (state.stackName) params.set("name", state.stackName);
  params.set("phase", "rollout");
  // SvelteKit 3 merges noScroll/keepFocus into `reset`; `noScroll: true`
  // is `reset: false`.
  await goto(`/stacks/creating?${params.toString()}`, {
    replaceState: true,
    reset: false,
  });

  beginJobTracking();
}

export async function retryStackLifecycle(
  kind: "deploy" | "provision",
): Promise<void> {
  if (!state.stackId || !state.jobId || state.retryingRollout) return;
  const failedJobId = state.jobId;
  const retryStackId = state.stackId;
  state.retryError = "";
  state.retryingRollout = true;
  try {
    const idempotencyKey = mintStackLifecycleRetryIdempotencyKey(
      retryStackId,
      failedJobId,
      kind,
    );
    const response =
      kind === "deploy"
        ? await deployWithFirstSetupApproval(retryStackId, idempotencyKey)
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
    state.retryError =
      error instanceof Error
        ? error.message
        : tr(
            "ui.stacksCreatingCreation-controller.couldNotStartLifecycleRetry",
          );
  } finally {
    state.retryingRollout = false;
  }
}

export async function retryStackKitRollout(): Promise<void> {
  if (!state.stackId || state.retryingRollout) return;
  state.retryError = "";
  state.retryingRollout = true;
  try {
    if (!state.jobId || (!state.lease?.id && !derived.modernRolloutRetry)) {
      state.retryError = tr(
        "ui.stacksCreatingCreation-controller.rolloutRetryRequiresTheExact",
      );
      return;
    }
    const response = await retryRolloutWithFirstSetupApproval(state.stackId, {
      source_job_id: state.jobId,
      ...(state.lease?.id ? { lease_id: state.lease.id } : {}),
    });
    await continueWithAcceptedRollout(
      response,
      tr("ui.stacksCreatingCreation-controller.retryingRolloutOnTheExisting"),
    );
  } catch (error) {
    state.retryError =
      error instanceof Error
        ? error.message
        : tr("ui.stacksCreatingCreation-controller.couldNotStartRolloutRetry");
  } finally {
    state.retryingRollout = false;
  }
}

export async function handleFailurePrimaryAction(): Promise<void> {
  if (derived.failureRetryDispatch?.kind === "rollout") {
    await retryStackKitRollout();
    return;
  }
  if (
    derived.failureRetryDispatch?.kind === "deploy" ||
    derived.failureRetryDispatch?.kind === "provision"
  ) {
    await retryStackLifecycle(derived.failureRetryDispatch.kind);
    return;
  }
  retryFromStart();
}

export async function resumeOverdueManagedRuntime(): Promise<void> {
  if (!state.stackId || !state.jobId || state.retryingRollout) return;
  const leaseId = state.lease?.id?.trim() || "";
  if (!leaseId) {
    state.retryError = tr(
      "ui.stacksCreatingCreation-controller.managedRolloutRecoveryWasNot",
    );
    return;
  }
  state.retryError = "";
  state.retryingRollout = true;
  try {
    const response = await resumeStackEnrollment(state.stackId, {
      job_id: state.jobId,
      lease_id: leaseId,
    });
    await continueWithAcceptedRollout(
      response,
      tr("ui.stacksCreatingCreation-controller.recoveringRolloutOnTheExact"),
    );
  } catch (error) {
    state.retryError =
      error instanceof Error
        ? error.message
        : tr("ui.stacksCreatingCreation-controller.couldNotResumeTheOverdue");
  } finally {
    state.retryingRollout = false;
  }
}

/**
 * `walletItemId` rebinds the stack to another Wallet server access item;
 * `password` replaces the stored one of a Homelab with its own vault.
 */
export async function retryRemoteSSHEnrollment(
  walletItemId?: string,
  password?: string,
): Promise<void> {
  if (!state.stackId || state.retryingRollout) return;
  state.retryError = "";
  state.pairingRecoveryError = "";
  state.homelabUnreachable = false;
  state.sshSignInRejected = false;
  state.retryingRollout = true;
  state.remoteEnrollmentFailed = false;
  derived.remoteEnrollmentActive = true;
  state.remoteEnrollmentMessage = tr(
    "ui.stacksCreatingCreation-controller.retryingSSHEnrollmentOnThe",
  );
  try {
    const response = await resumeRemoteEnrollment(state.stackId, {
      pairing_job_id: state.pairingJobId || undefined,
      ...(walletItemId ? { ssh_wallet_item_id: walletItemId } : {}),
      ...(password ? { password } : {}),
    });
    const nextPairingJobId = response.pairing_job_id?.trim() || "";
    if (nextPairingJobId) {
      state.pairingJobId = nextPairingJobId;
      if (state.creationOperation === "add-server" && !state.jobId) {
        state.jobId = nextPairingJobId;
      }
    }
    if (response.server_remote_host) {
      state.remoteServerHost = response.server_remote_host;
    }
    if (response.server_remote_user) {
      state.remoteServerUser = response.server_remote_user;
    }
    if (response.server_remote_port) {
      state.remoteServerPort = response.server_remote_port;
    }
    applyPlannedServerTarget(response as unknown as Record<string, unknown>);
    state.guardConnectionWaitStartedAt = Date.now();
    if (!state.pollingInterval && state.pairingJobId) {
      state.pollingInterval = setInterval(pollJobStatus, BASE_POLL_INTERVAL);
      void pollJobStatus();
    }
  } catch (error) {
    state.remoteEnrollmentFailed = true;
    derived.remoteEnrollmentActive = false;
    state.pairingRecoveryError = sanitizeSensitiveText(
      error instanceof Error
        ? error.message
        : tr("ui.stacksCreatingCreation-controller.couldNotRetryRemoteSSH"),
    );
  } finally {
    state.retryingRollout = false;
  }
}
