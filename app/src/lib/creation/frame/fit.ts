import type {
  WizardCapacity,
  WizardRecommendationRequest,
} from "#lib/api/unifier.js";
import type { Worker } from "#lib/api/workers.js";
import { capacityHint, type CapacityHint } from "#lib/wizard/capacity-view.js";
import { wizardRequestKey } from "#lib/wizard/WizardPreviewController.js";
import {
  applyServerProvisioningMode,
  selectedCanonicalUseCasesFromGoals,
  type GoalConfigKey,
  type StackConfig,
  type WizardPreviewState,
} from "#lib/wizard/index.js";
import { isManagedProviderID } from "#lib/wizard/managed-providers.js";
import type { CreationStage } from "#lib/wizard/creationGoals.js";
import type { CreationSession, CreationStepKey } from "../core/index";
import type { CreationFrameOptions } from "./options";

/**
 * Whether the selected use cases fit the chosen server, as advice (never a
 * gate): the capacity of the recommendations answer to exactly this
 * selection and server; while a changed question is being asked there is no
 * answer, never the earlier one.
 */
export interface CapacityAnswerHost {
  readonly recommendationState: WizardPreviewState;
  readonly config: StackConfig;
}

export function capacityAnswerValue(
  request: WizardRecommendationRequest | null,
  host: CapacityAnswerHost,
): { assessed: boolean; capacity?: WizardCapacity } | undefined {
  const state = host.recommendationState;
  // A server whose size is not known yet (to be connected, one-liner) or
  // nothing selected gets no advice: the answer would be about another question.
  if (
    !request ||
    selectedCanonicalUseCasesFromGoals(host.config.goals).length === 0
  )
    return undefined;
  // Only the answer to the question on screen now counts: while a changed
  // selection or server is being asked (or before the state caught up with
  // it) nothing is shown, never the earlier answer.
  if (state.phase === "idle" || state.key !== wizardRequestKey(request))
    return undefined;
  if (state.phase === "resolved")
    return { assessed: true, capacity: state.result.capacity };
  // A failed answer is not a fit, and is said so.
  return state.phase === "degraded" ? { assessed: true } : undefined;
}

export interface CapacityHintHost {
  readonly config: StackConfig;
  readonly current: CreationStepKey;
  readonly options: CreationFrameOptions;
  readonly workers: readonly Worker[];
}

export function capacityHintValue(
  host: CapacityHintHost,
  answer: { assessed: boolean; capacity?: WizardCapacity } | undefined,
): CapacityHint | undefined {
  if (!answer) return undefined;
  return capacityHint(answer.capacity, {
    currentOfferingId: host.config.runtimeOfferingId,
    managed: host.config.serverProvisioning.mode === "kombify-cloud",
    assessed: answer.assessed,
    existingRamMb:
      host.current === "goals" && !host.options.homelab?.selected
        ? host.workers
            .filter((worker) => worker.approved && (worker.ram_mb ?? 0) > 0)
            .reduce((total, worker) => total + (worker.ram_mb ?? 0), 0)
        : undefined,
  });
}

export interface FitRecoveryHost {
  config: StackConfig;
  options: CreationFrameOptions;
  workers: readonly Worker[];
  interacted: boolean;
  userEdited: boolean;
  goalsStage: CreationStage;
  session: CreationSession;
  setUseCaseSetting(
    goal: GoalConfigKey,
    settingId: string,
    value: string | boolean,
  ): void;
  leaveOutForCapacity(goal: string): void;
  recheckServerFit(): void;
}

/** Applies one actionable fit recovery without erasing the user's choices. */
export function applyFitRecoveryValue(
  host: FitRecoveryHost,
  recovery: {
    action: string;
    provider_id?: string;
    offering_id?: string;
    server_id?: string;
    profile?: string;
    goal?: string;
  },
): void {
  if (host.interacted) host.userEdited = true;
  switch (recovery.action) {
    case "use_owned_server": {
      if (!host.options.homelab || !recovery.server_id) return;
      const homelab = host.options.homelab;
      const matchedWorker = host.workers.find(
        (worker) =>
          worker.id === recovery.server_id ||
          worker.server_id === recovery.server_id,
      );
      const targetServerId =
        homelab.servers.find((server) => server.id === recovery.server_id)
          ?.id ??
        (matchedWorker?.server_id
          ? homelab.servers.find(
              (server) => server.id === matchedWorker.server_id,
            )?.id
          : undefined);
      if (!targetServerId) return;
      if (host.config.serverProvisioning.mode === "kombify-cloud") {
        applyServerProvisioningMode(host.config, "install-command");
      }
      homelab.select(targetServerId);
      break;
    }
    case "switch_provider":
      if (isManagedProviderID(recovery.provider_id)) {
        host.config.providerId = recovery.provider_id;
        host.config.providerChosen = true;
        host.options.onmanagedproviderselect?.(recovery.provider_id);
      }
      if (
        recovery.offering_id === "monthly-runtime-standard" ||
        recovery.offering_id === "monthly-runtime-premium" ||
        recovery.offering_id === "monthly-runtime-large"
      ) {
        host.config.runtimeOfferingId = recovery.offering_id;
      }
      break;
    case "switch_offering":
      if (
        recovery.offering_id === "monthly-runtime-standard" ||
        recovery.offering_id === "monthly-runtime-premium" ||
        recovery.offering_id === "monthly-runtime-large"
      ) {
        host.config.runtimeOfferingId = recovery.offering_id;
      }
      break;
    case "switch_profile":
      if (
        recovery.goal === "photos" &&
        (recovery.profile === "immich-lite" ||
          recovery.profile === "ente-photos")
      ) {
        host.setUseCaseSetting("photos", "backend", recovery.profile);
      } else {
        host.goalsStage = "configure";
        host.session.open("goals");
      }
      break;
    case "omit_use_case":
      if (recovery.goal) host.leaveOutForCapacity(recovery.goal);
      break;
    case "refresh_inventory":
      host.recheckServerFit();
      break;
    case "review_selection":
      host.goalsStage = "configure";
      host.session.open("goals");
      break;
  }
}
