import { tr } from "#lib/i18n.svelte.js";
import { sanitizeSensitiveText } from "#lib/security/sensitive-data.js";
import { getJob } from "#lib/api/jobs.js";
import { repairStackComponent } from "#lib/api/stacks.js";
import { parseApiError } from "#lib/api/errors.js";
import { resolveGuidance } from "#lib/support/server-outcome.js";
import {
  isRunningJobStatus,
  type DegradedCompletion,
} from "../creation-results.js";
import { state } from "./state.svelte.js";
import { REPAIR_POLL_INTERVAL, type RepairTracker } from "./types.js";

export function stopRepairPolling(): void {
  for (const timer of state.repairPollTimers.values()) clearTimeout(timer);
  state.repairPollTimers.clear();
}

export function resetDegradedCompletion(): void {
  stopRepairPolling();
  state.degradedCompletion = null;
  state.repairTrackers = {};
  state.operationRefs = { reasonCodes: [] };
}

function setRepairTracker(component: string, tracker: RepairTracker): void {
  state.repairTrackers = { ...state.repairTrackers, [component]: tracker };
}

// Automatic repairs already running on the server are followed through their
// own job, so the row reflects the repair rather than the finished rollout.
export function trackAutomaticRepairs(degraded: DegradedCompletion): void {
  for (const component of degraded.components) {
    const repair = component.repair;
    if (
      repair?.jobId &&
      (repair.status === "scheduled" || repair.status === "running") &&
      !state.repairTrackers[component.component]
    ) {
      setRepairTracker(component.component, {
        status: repair.status,
        jobId: repair.jobId,
      });
      scheduleRepairPoll(component.component, repair.jobId);
    }
  }
}

function scheduleRepairPoll(component: string, repairJobId: string): void {
  if (state.pageDestroyed) return;
  clearTimeout(state.repairPollTimers.get(component));
  state.repairPollTimers.set(
    component,
    setTimeout(
      () => void pollRepairJob(component, repairJobId),
      REPAIR_POLL_INTERVAL,
    ),
  );
}

async function pollRepairJob(
  component: string,
  repairJobId: string,
): Promise<void> {
  state.repairPollTimers.delete(component);
  if (
    state.pageDestroyed ||
    state.repairTrackers[component]?.jobId !== repairJobId
  ) {
    return;
  }
  try {
    const job = await getJob(repairJobId);
    if (state.repairTrackers[component]?.jobId !== repairJobId) return;
    const jobStatus = job.state || "pending";
    if (jobStatus === "completed" || jobStatus === "success") {
      setRepairTracker(component, { status: "repaired", jobId: repairJobId });
      return;
    }
    if (
      jobStatus === "failed" ||
      jobStatus === "error" ||
      jobStatus === "canceled"
    ) {
      setRepairTracker(component, {
        status: "failed",
        jobId: repairJobId,
        message: job.user_guidance?.title || undefined,
      });
      return;
    }
    // A queued automatic repair stays "scheduled" until its job runs.
    if (isRunningJobStatus(jobStatus)) {
      setRepairTracker(component, { status: "running", jobId: repairJobId });
    }
  } catch (error) {
    console.warn("Repair job lookup failed:", error);
  }
  scheduleRepairPoll(component, repairJobId);
}

export async function repairDegradedComponent(
  component: string,
): Promise<void> {
  if (
    !state.stackId ||
    state.repairTrackers[component]?.status === "requesting"
  ) {
    return;
  }
  setRepairTracker(component, { status: "requesting" });
  try {
    const response = await repairStackComponent(state.stackId, { component });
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
