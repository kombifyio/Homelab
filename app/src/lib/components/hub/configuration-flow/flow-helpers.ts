import { getClientBootstrap } from "#lib/client/bootstrap.js";
import { analyticsRelease } from "#lib/config.js";
import { authStore } from "#lib/stores/auth.svelte.js";
import { createDefaultConfig, type StackConfig } from "#lib/wizard/index.js";
import { CANONICAL_USE_CASE_GOALS } from "#lib/wizard/standardBundle.js";
import {
  buildHomelabCreationEventProperties,
  createPostHogClient,
  toHomelabAnalyticsUser,
  type HomelabCreationEventInput,
} from "#lib/analytics/posthog.js";

export const TARGET_PREFIX = "server:";

// Adding use cases to a home starts with none chosen: only a first setup
// starts with Files, and what is sent is what the person picked.
export function noUseCases(): StackConfig {
  const config = createDefaultConfig();
  if (config.goals) {
    for (const goal of CANONICAL_USE_CASE_GOALS) config.goals[goal] = false;
    config.goals.everything = false;
  }
  return config;
}

export function buildDraftKey(
  draftScope: string | undefined,
  draftServer: string,
  focusGoal: string,
): string {
  return (
    draftScope ??
    `${
      /^[A-Za-z0-9_.:-]{1,160}$/.test(draftServer)
        ? `stack-install-${draftServer}`
        : "stack-create"
    }${focusGoal ? `:use-case-${focusGoal}` : ""}`
  );
}

export function countEnabledValues(record: object | undefined): number {
  return Object.values(record ?? {}).filter((value) => value === true).length;
}

export function stackCreationAnalyticsInput(
  config: StackConfig,
  extra: HomelabCreationEventInput = {},
): HomelabCreationEventInput {
  return {
    wizardType: config.wizardType,
    provider: config.provider,
    stackMode: config.serverMode,
    serverProvisioningMode: config.serverProvisioning?.mode,
    serviceCount: countEnabledValues(config.services),
    goalCount: countEnabledValues(config.goals),
    ...extra,
  };
}

export type StackCreationAnalyticsEvent =
  | "homelab:stack_create_started"
  | "homelab:pipeline_previewed"
  | "homelab:stack_created"
  | "homelab:stack_create_failed";

export function captureStackCreationEvent(
  event: StackCreationAnalyticsEvent,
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
