import { sanitizeSensitiveText } from "#lib/security/sensitive-data.js";
import {
  createRuntimeTaskList,
  type Task,
  type TaskTimeline,
} from "#lib/wizard/index.js";
import { asRecord } from "../creation-results.js";
import { TASK_TIMELINE_STORAGE_PREFIX } from "./types.js";

export function readStoredTaskTimeline(jobId: string): TaskTimeline | null {
  try {
    const stored = sessionStorage.getItem(TASK_TIMELINE_STORAGE_PREFIX + jobId);
    const parsed: unknown = stored ? JSON.parse(stored) : null;
    if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) {
      return parsed as TaskTimeline;
    }
  } catch {
    // Storage unavailable or corrupt: timers start from this observation.
  }
  return null;
}

export function writeStoredTaskTimeline(
  jobId: string,
  timeline: TaskTimeline,
): void {
  try {
    sessionStorage.setItem(
      TASK_TIMELINE_STORAGE_PREFIX + jobId,
      JSON.stringify(timeline),
    );
  } catch {
    // Storage unavailable: timers fall back to this tab's memory.
  }
}

export function resetTasksForRolloutRetry(): Task[] {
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

// The error the user reads on a failed task, scrubbed of secrets and capped.
export function failureErrorText(task: Task): string {
  const error = [task.errorMessage, task.errorDetails]
    .map((part) => part?.trim() ?? "")
    .filter((part, index, parts) => part && parts.indexOf(part) === index)
    .join("\n\n");
  return sanitizeSensitiveText(error).slice(0, 2_000);
}

export function extractLegacyJobFailureFields(job: unknown): {
  legacyCurrentStep?: string;
  legacyErrorMessage?: string;
  resultErrorDetails?: string;
} {
  const jobRecord = asRecord(job);
  const resultRecord = asRecord(jobRecord?.result);
  return {
    legacyCurrentStep:
      typeof jobRecord?.current_step === "string"
        ? jobRecord.current_step
        : undefined,
    legacyErrorMessage:
      typeof jobRecord?.error_message === "string"
        ? jobRecord.error_message
        : undefined,
    resultErrorDetails:
      typeof resultRecord?.error_details === "string"
        ? resultRecord.error_details
        : undefined,
  };
}
