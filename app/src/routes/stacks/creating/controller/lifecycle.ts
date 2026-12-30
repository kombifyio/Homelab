import { tr } from "#lib/i18n.svelte.js";
import { updateTasksWithError } from "#lib/wizard/index.js";
import { normalizeCreationOperation } from "../creation-results.js";
import {
  adoptActiveWizardRun,
  adoptPairingTransport,
  adoptSetupJobOfPairing,
  syncTaskListForOperation,
} from "./adoption.js";
import {
  capturedCreationFailureJobIds,
  capturedRolloutResultKeys,
} from "./analytics.js";
import { derived } from "./derived.svelte.js";
import {
  loadBinaryPins,
  loadConnectCommand,
  pollRemoteEnrollmentJob,
  startConnectionPolling,
  startRemoteEnrollmentPolling,
  stopConnectionPolling,
  stopRemoteEnrollmentPolling,
} from "./pairing.js";
import { beginJobTracking, pollJobStatus, stopPolling } from "./polling.js";
import { resetDegradedCompletion, stopRepairPolling } from "./repair.js";
import { resetStateFields, state } from "./state.svelte.js";

export function resetCreationState(): void {
  stopPolling();
  stopConnectionPolling();
  resetStateFields();
  resetDegradedCompletion();
  capturedCreationFailureJobIds.clear();
  capturedRolloutResultKeys.clear();
}

function pollWhenVisible(): void {
  if (
    document.visibilityState !== "visible" ||
    !state.jobId ||
    !state.pollingInterval
  ) {
    return;
  }
  state.nextPollAttemptAt = 0;
  void pollJobStatus();
}

export async function mount(): Promise<void> {
  resetCreationState();
  document.addEventListener("visibilitychange", pollWhenVisible);
  state.progressClock = Date.now();
  state.progressClockTimer ??= setInterval(() => {
    state.progressClock = Date.now();
  }, 1000);

  // URL identifies the immediate handoff; the ledger supplies durable
  // context and is also sufficient for dashboard/cross-device resume.
  const params = new URLSearchParams(window.location.search);
  state.jobId = params.get("job_id") || params.get("job") || "";
  state.stackName =
    params.get("name") ||
    tr("ui.stacksCreatingCreation-controller.newStackKitDeployment");
  state.stackId = params.get("stack_id") || params.get("stack") || "";
  state.creationOperation =
    normalizeCreationOperation(params.get("operation")) || "stack";
  syncTaskListForOperation();
  await adoptActiveWizardRun(state.jobId);
  if (state.pageDestroyed) return;
  state.pairingJobId = state.pairingJobId || params.get("pairing_job_id") || "";
  await adoptPairingTransport();
  if (state.pageDestroyed) return;
  await adoptSetupJobOfPairing();
  if (state.pageDestroyed) return;
  syncTaskListForOperation();

  if (!state.jobId && !derived.hasFailed) {
    state.initError = tr(
      "ui.stacksCreatingCreation-controller.missingJobReferencePleaseStart",
    );
    state.tasks = updateTasksWithError(state.tasks, {
      error: tr("ui.stacksCreatingCreation-controller.noJobFound"),
      error_details: tr(
        "ui.stacksCreatingCreation-controller.thisPageRequiresAJob",
      ),
    });
  }

  try {
    await loadConnectCommand();
  } catch {
    state.pairingRecoveryError = tr("connect.unavailable");
  }
  if (state.pageDestroyed) return;
  void loadBinaryPins();

  if (state.jobId) {
    beginJobTracking();
    startRemoteEnrollmentPolling();
    if (
      derived.remoteEnrollmentSucceeded ||
      state.serverProvisioningMode === "connect-remote"
    ) {
      void pollRemoteEnrollmentJob();
      startConnectionPolling();
    }
  }
}

export function unmount(): void {
  state.pageDestroyed = true;
  document.removeEventListener("visibilitychange", pollWhenVisible);
  if (state.progressClockTimer) clearInterval(state.progressClockTimer);
  state.progressClockTimer = null;
  stopPolling();
  stopRepairPolling();
  stopRemoteEnrollmentPolling();
  stopConnectionPolling();
}

// Retry the job read now instead of waiting for the backoff.
export function reconnect(): void {
  if (!state.jobId) return;
  beginJobTracking();
}
