import { tr } from "#lib/i18n.svelte.js";
import { goto } from "$app/navigation";
import { getJob, streamJobProgress } from "#lib/api/jobs.js";
import { getRuntimeLogs } from "#lib/api/runtime-logs.js";
import { ApiRequestError } from "#lib/api/client.js";
import {
  latestOwnerProgress,
  rolloutPaceShare,
  updateTasksFromJob,
  updateTasksWithError,
  withOwnerProgress,
} from "#lib/wizard/index.js";
import { withModernPhase } from "#lib/wizard/modern-rollout.js";
import {
  asRecord,
  buildFailureDetails,
  buildFailureFallback,
  extractDegradedCompletion,
  extractOperationReferences,
  extractStackKitIdentityHandoff,
  getString,
  hasVerifiedRuntimeResult,
  markDegradedTasks,
  normalizeJobResult,
} from "../creation-results.js";
import {
  applyJobResult,
  ensureRuntimeTaskList,
  syncTaskListForOperation,
} from "./adoption.js";
import {
  captureCreationFailure,
  captureRolloutResultOnce,
  rolloutAnalyticsInput,
} from "./analytics.js";
import { derived } from "./derived.svelte.js";
import {
  ensurePairingCommandPrepared,
  pollRemoteEnrollmentJob,
  startConnectionPolling,
  startRemoteEnrollmentPolling,
} from "./pairing.js";
import { resetDegradedCompletion, trackAutomaticRepairs } from "./repair.js";
import { resetFirstSetupOutcome, state } from "./state.svelte.js";
import {
  extractLegacyJobFailureFields,
  readStoredTaskTimeline,
  resetTasksForRolloutRetry,
  writeStoredTaskTimeline,
} from "./timeline.js";
import {
  BASE_POLL_INTERVAL,
  MAX_POLL_BACKOFF_MS,
  MAX_POLL_ERRORS,
  OWNER_PROGRESS_LOG_WINDOW,
  runtimeTaskIds,
  SSE_RETRY_BASE_MS,
  SSE_RETRY_MAX_MS,
  SSE_SAFETY_POLL_INTERVAL,
} from "./types.js";

function restoreTaskTimeline(): void {
  if (Object.keys(state.taskTimelineMemo).length > 0) return;
  const stored = readStoredTaskTimeline(state.jobId);
  if (stored) state.taskTimelineMemo = stored;
}

function persistTaskTimeline(): void {
  writeStoredTaskTimeline(state.jobId, derived.taskTimeline);
}

async function refreshOwnerProgress(forJobId: string): Promise<void> {
  const applying = state.tasks.some(
    (task) => task.id === "stackkit_rollout" && task.status === "running",
  );
  if (!applying || state.ownerProgressRefreshing) return;
  state.ownerProgressRefreshing = true;
  try {
    const progress = latestOwnerProgress(
      await getRuntimeLogs({ jobId: forJobId }, OWNER_PROGRESS_LOG_WINDOW),
    );
    if (forJobId !== state.jobId || state.pageDestroyed || !progress) return;
    // Owner pacing continues from the share the time-paced bar had reached when
    // the owners first reported for this job.
    const floor =
      state.reportedOwnerProgress?.jobId === forJobId
        ? state.reportedOwnerProgress.progress.floor
        : rolloutPaceShare(state.tasks, derived.taskTimeline, Date.now());
    state.reportedOwnerProgress = {
      jobId: forJobId,
      progress: { ...progress, floor },
    };
    state.tasks = withOwnerProgress(state.tasks, progress);
  } catch {
    // Owner progress is an addition to the job state: without it the page
    // keeps its time-based pacing.
  } finally {
    state.ownerProgressRefreshing = false;
  }
}

export function stopPolling(): void {
  if (state.pollingInterval) {
    clearInterval(state.pollingInterval);
    state.pollingInterval = null;
  }
  if (state.jobStreamClose) {
    state.jobStreamClose();
    state.jobStreamClose = null;
  }
  if (state.streamRetryTimer) {
    clearTimeout(state.streamRetryTimer);
    state.streamRetryTimer = null;
  }
  state.streamRetryAttempt = 0;
  state.nextPollAttemptAt = 0;
  startRemoteEnrollmentPolling();
}

export function restoreFastPolling(): void {
  if (!state.sseActive) return;
  state.sseActive = false;
  if (state.pollingInterval) {
    clearInterval(state.pollingInterval);
    state.pollingInterval = setInterval(pollJobStatus, BASE_POLL_INTERVAL);
  }
}

// A dropped stream falls back to fast polling immediately; the stream itself
// is re-armed with bounded backoff so a long creation keeps its accelerator.
function scheduleStreamRetry(): void {
  if (state.pageDestroyed || state.streamRetryTimer || !state.jobId) return;
  if (state.backendCompleted || derived.hasFailed) return;
  const delay = Math.min(
    SSE_RETRY_BASE_MS * 2 ** state.streamRetryAttempt,
    SSE_RETRY_MAX_MS,
  );
  state.streamRetryAttempt += 1;
  state.streamRetryTimer = setTimeout(() => {
    state.streamRetryTimer = null;
    if (state.pageDestroyed || state.backendCompleted || derived.hasFailed) {
      return;
    }
    startJobStream();
  }, delay);
}

// SSE accelerator: events only trigger a full poll (the stream payload
// lacks the job result the page renders from). While the stream is healthy
// polling slows to a safety net; a done event or stream failure restores
// the fast interval (the terminal poll stops everything itself).
export function startJobStream(): void {
  if (!state.jobId || state.jobStreamClose) return;
  let fellBack = false;
  const close = streamJobProgress(state.jobId, {
    onEvent: (eventName) => {
      state.streamRetryAttempt = 0;
      if (eventName === "done") {
        state.jobStreamClose = null;
        restoreFastPolling();
      } else if (!state.sseActive) {
        state.sseActive = true;
        if (state.pollingInterval) {
          clearInterval(state.pollingInterval);
          state.pollingInterval = setInterval(
            pollJobStatus,
            SSE_SAFETY_POLL_INTERVAL,
          );
        }
      }
      void pollJobStatus();
    },
    onFallback: () => {
      fellBack = true;
      state.jobStreamClose = null;
      restoreFastPolling();
      scheduleStreamRetry();
    },
  });
  // The handlers may fire synchronously (constructor failure); do not
  // resurrect a stream reference the fallback already cleared.
  if (!fellBack) {
    state.jobStreamClose = close;
  }
}

export function beginJobTracking(): void {
  if (!state.jobId || state.pageDestroyed) return;
  restoreTaskTimeline();
  stopPolling();
  state.pollErrorCount = 0;
  state.nextPollAttemptAt = 0;
  state.streamRetryAttempt = 0;
  state.pollingInProgress = false;
  void pollJobStatus();
  state.pollingInterval = setInterval(pollJobStatus, BASE_POLL_INTERVAL);
  startJobStream();
}

// Another tab, a reload or the backend recovery handed this run to a new job.
// The run continues there: a failed view is reset to the retry position, a
// running one keeps its reached progress.
async function followReplacementJob(replacementJobId: string): Promise<void> {
  stopPolling();
  state.jobId = replacementJobId;
  resetFirstSetupOutcome();
  state.backendCompleted = false;
  resetDegradedCompletion();
  state.jobState = "";
  state.jobRetryable = undefined;
  state.jobWaitReason = "";
  state.jobNextResumeAt = "";
  state.jobResumeAvailableAt = "";
  state.jobResumeAvailable = false;
  if (state.tasks.some((task) => task.status === "failed")) {
    state.tasks = resetTasksForRolloutRetry();
  }
  const params = new URLSearchParams(window.location.search);
  params.set("job_id", replacementJobId);
  params.delete("job");
  await goto(`/stacks/creating?${params.toString()}`, {
    replaceState: true,
    reset: false,
  });
  if (state.pageDestroyed || state.jobId !== replacementJobId) return;
  beginJobTracking();
}

// Poll job status from API with exponential backoff on errors
export async function pollJobStatus(): Promise<void> {
  if (!state.jobId || state.pollingInProgress) return;
  if (Date.now() < state.nextPollAttemptAt) return;
  state.pollingInProgress = true;
  state.connectionClock = Date.now();

  const polledJobId = state.jobId;
  try {
    const job = await getJob(polledJobId);
    // The page switched to another job (retry, resume, replacement) while
    // this request was in flight: its answer belongs to the old job.
    if (polledJobId !== state.jobId || state.pageDestroyed) return;
    state.pollErrorCount = 0; // Reset on success
    state.nextPollAttemptAt = 0;
    state.connectionIssue = "";

    const replacementJobId = job?.superseded_by_job_id?.trim() || "";
    if (replacementJobId && replacementJobId !== polledJobId) {
      await followReplacementJob(replacementJobId);
      return;
    }

    if (job) {
      state.jobType = job.type || state.jobType;
      const jobStatus = job.state || "pending";
      state.jobState = jobStatus;
      state.jobRetryable = job.retryable;
      state.jobWaitReason = job.wait_reason?.trim() || "";
      state.jobNextResumeAt = job.next_resume_at?.trim() || "";
      state.jobResumeAvailableAt = job.resume_available_at?.trim() || "";
      state.jobResumeAvailable = job.resume_available === true;
      const nextJobMessage =
        job.message ||
        (state.tasks.some((task) => task.id === job.current_step)
          ? ""
          : job.current_step) ||
        "";
      state.latestJobMessage = nextJobMessage || state.latestJobMessage || "";
      const result = normalizeJobResult(job.result);
      if (result) {
        applyJobResult(result);
      }
      state.operationRefs = extractOperationReferences(job, result);
      syncTaskListForOperation();
      if (
        state.creationOperation !== "add-server" &&
        typeof job.step === "string" &&
        runtimeTaskIds.has(job.step)
      ) {
        ensureRuntimeTaskList();
      }

      // Handle failed jobs with detailed error info
      if (jobStatus === "failed" || jobStatus === "error") {
        const { legacyCurrentStep, legacyErrorMessage, resultErrorDetails } =
          extractLegacyJobFailureFields(job);
        const failureError =
          job.error || job.message || legacyErrorMessage || legacyCurrentStep;
        const backendDetails =
          job.error_details || resultErrorDetails || legacyErrorMessage;
        const failureDetails = buildFailureDetails(
          job,
          result,
          buildFailureFallback(failureError, backendDetails),
          state.stackId,
        );

        captureCreationFailure(job, failureError, failureDetails);

        state.tasks = updateTasksWithError(state.tasks, {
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
      state.tasks = withOwnerProgress(
        withModernPhase(
          updateTasksFromJob(state.tasks, job),
          state.modernRollout,
        ),
        derived.ownerProgress,
      );
      persistTaskTimeline();
      void refreshOwnerProgress(polledJobId);

      await pollRemoteEnrollmentJob();

      if (jobStatus === "completed" || jobStatus === "success") {
        state.backendCompleted = true;
        const resultRecord = result || {};
        const verifiedRuntime = hasVerifiedRuntimeResult(resultRecord);
        const identityHandoff = extractStackKitIdentityHandoff(resultRecord);
        state.degradedCompletion = extractDegradedCompletion(jobStatus, result);
        if (state.degradedCompletion) {
          state.tasks = markDegradedTasks(
            state.tasks,
            state.degradedCompletion,
          );
          trackAutomaticRepairs(state.degradedCompletion);
        }
        const missingCloudHandoff =
          state.creationOperation === "stack" &&
          state.serverProvisioningMode === "kombify-cloud" &&
          !verifiedRuntime &&
          !state.degradedCompletion;
        if (missingCloudHandoff) {
          state.tasks = updateTasksWithError(state.tasks, {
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
              jobId: (job as { id?: string }).id ?? state.jobId,
              stackId: state.stackId,
              runtimePhase:
                getString(resultRecord, ["runtime_phase"]) ||
                state.runtimePhase,
              verificationStatus:
                getString(resultRecord, ["verification_status"]) ||
                state.verificationStatus,
              errorCode: "runtime_verification_missing",
              identityHandoffPresent: false,
            }),
          );
          stopPolling();
        } else {
          captureRolloutResultOnce(
            "homelab:rollout_completed",
            rolloutAnalyticsInput({
              jobId: (job as { id?: string }).id ?? state.jobId,
              stackId: state.stackId,
              runtimePhase:
                getString(resultRecord, ["runtime_phase"]) ||
                state.runtimePhase,
              verificationStatus:
                getString(resultRecord, ["verification_status"]) ||
                state.verificationStatus,
              proofKeyCount: Object.keys(
                asRecord(resultRecord.runtime_proof) ?? state.runtimeProof,
              ).length,
              identityHandoffPresent: Boolean(identityHandoff),
            }),
          );
        }
        stopPolling();
        startConnectionPolling();
        startRemoteEnrollmentPolling();
        if (state.serverProvisioningMode !== "connect-remote") {
          ensurePairingCommandPrepared();
        }
        return;
      }

      // A canceled job must not leave the page in an endless spinner: surface
      // it as a failure with the normal retry path.
      if (job.state === "canceled") {
        state.tasks = updateTasksWithError(state.tasks, {
          step: job.step || state.tasks[0]?.id,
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

    if (polledJobId !== state.jobId || state.pageDestroyed) return;

    // Session expiry is not a network problem: say so instead of telling the
    // user to check their connection. A failed gateway token fetch is a
    // transient 401 the client creates itself and counts as a network blip.
    const authFailure =
      e instanceof ApiRequestError &&
      (e.status === 401 || e.status === 403) &&
      e.code !== "gateway_auth_unavailable";
    if (authFailure) state.connectionIssue = "auth";

    state.pollErrorCount += 1;
    // Keep trying with bounded exponential backoff; only tell the user after
    // repeated failures, and keep the background retries running.
    state.nextPollAttemptAt =
      Date.now() +
      Math.min(
        BASE_POLL_INTERVAL * 2 ** (state.pollErrorCount - 1),
        MAX_POLL_BACKOFF_MS,
      );
    if (!authFailure && state.pollErrorCount >= MAX_POLL_ERRORS) {
      state.connectionIssue = "offline";
    }
  } finally {
    // A switch to another job already restarted tracking for that job.
    if (polledJobId === state.jobId) state.pollingInProgress = false;
  }
}
