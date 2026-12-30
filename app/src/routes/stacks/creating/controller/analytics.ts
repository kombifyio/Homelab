import { getClientBootstrap } from "#lib/client/bootstrap.js";
import { withSentry } from "#lib/observability/sentry-lazy.js";
import { analyticsRelease } from "#lib/config.js";
import { authStore } from "#lib/stores/auth.svelte.js";
import {
  buildHomelabCreationEventProperties,
  createPostHogClient,
  toHomelabAnalyticsUser,
  type HomelabCreationEventInput,
} from "#lib/analytics/posthog.js";
import { parseManagedRuntimeProviderError } from "#lib/wizard/index.js";
import { sanitizeSentrySummary } from "../creation-results.js";
import { state } from "./state.svelte.js";

export const capturedCreationFailureJobIds = new Set<string>();
export const capturedRolloutResultKeys = new Set<string>();

export function rolloutAnalyticsInput(
  extra: HomelabCreationEventInput = {},
): HomelabCreationEventInput {
  return {
    stackId: state.stackId,
    jobId: state.jobId,
    serverProvisioningMode: state.serverProvisioningMode,
    creationOperation: state.creationOperation,
    runtimePhase: state.runtimePhase,
    verificationStatus: state.verificationStatus,
    proofKeyCount: Object.keys(state.runtimeProof).length,
    identityHandoffPresent: Boolean(state.stackKitHandoff),
    ...extra,
  };
}

export function captureRolloutEvent(
  event: "homelab:rollout_completed" | "homelab:rollout_failed",
  input: HomelabCreationEventInput,
): void {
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

export function captureRolloutResultOnce(
  event: "homelab:rollout_completed" | "homelab:rollout_failed",
  input: HomelabCreationEventInput,
): void {
  const id = input.jobId?.trim() || state.jobId || "unknown";
  const key = `${event}:${id}`;
  if (capturedRolloutResultKeys.has(key)) return;
  capturedRolloutResultKeys.add(key);
  captureRolloutEvent(event, input);
}

export function captureCreationFailure(
  job: { id?: string; state?: string; status?: string; step?: string },
  error?: string,
  details?: string,
): void {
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
      stackId: state.stackId,
      errorCode:
        providerInfo.code || job.step || job.state || job.status || "failed",
      runtimePhase: state.runtimePhase,
      verificationStatus: state.verificationStatus,
      identityHandoffPresent: Boolean(state.stackKitHandoff),
    }),
  );
  // Read now: the call may run after the SDK has loaded, when this state moved on.
  const failedStackId = state.stackId;
  const failedMode = state.serverProvisioningMode;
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
