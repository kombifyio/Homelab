/**
 * The one way a creation becomes a run: the process names its request builder
 * and its attempt key, every frame posts through here, and the same durable run
 * then drives the Creation Screen or inline progress. The run stays on the
 * server, so a failed attempt is retried from the wizard with the same key.
 */
import {
  createWizardRun,
  getActiveWizardRun,
  wizardRunNeedsAttention,
  type WizardRunRequest,
  type WizardRunResponse,
} from "#lib/api/wizardRuns.js";
import type { LayoutRecommendationAcceptance } from "#lib/api/layout.js";
import {
  clearExtendWizardIdempotencyKey,
  clearJoinWizardIdempotencyKeys,
  clearStackCreationIdempotencyKey,
  clearSubmittedJoinWizardIdempotencyKey,
  hasWizardAttempt,
  mintExtendWizardIdempotencyKey,
  mintJoinWizardIdempotencyKey,
  mintStackCreationIdempotencyKey,
  type WizardAttemptMode,
} from "#lib/wizard/idempotency-keys.js";
import { connectedServerId } from "#lib/wizard/connected-server.js";
import {
  WizardInputError,
  buildExtendRunRequest,
  buildFoundRunRequest,
  buildJoinRunRequest,
} from "#lib/wizard/wizardRunRequest.js";
import { parseWizardConflictRecovery } from "#lib/wizard/wizard-conflict-recovery.js";
import { parseApiError } from "#lib/api/errors.js";
import { tr, type MessageKey } from "#lib/i18n.svelte.js";
import type { StackConfig } from "#lib/wizard/types.js";
import type { CreationProcess } from "./core/index";
import { emitCreationEvent } from "./host";

export interface CreationRunTarget {
  /** The deployment the process adds to. */
  stackId?: string;
  stackName?: string;
  /** Already enrolled server a new deployment starts on, or that joins one. */
  existingServerId?: string;
  layoutRecommendation?: LayoutRecommendationAcceptance;
}

function selectedServiceKeys(config: StackConfig): string[] {
  return Object.entries(config.services)
    .filter(([, enabled]) => enabled)
    .map(([name]) => name);
}

function requestFor(
  process: CreationProcess,
  config: StackConfig,
  target: CreationRunTarget,
): WizardRunRequest {
  switch (process.run) {
    case "join":
      return buildJoinRunRequest(
        config,
        target.stackId ?? "",
        target.stackName ?? "",
        selectedServiceKeys(config),
        target.layoutRecommendation,
        process.key === "join-on-server" ? target.existingServerId : undefined,
      );
    case "extend":
      return buildExtendRunRequest(
        config,
        target.stackId ?? "",
        target.stackName ?? "",
        target.layoutRecommendation,
      );
    case "found":
      return buildFoundRunRequest(
        config,
        // Without a chosen server it is the one Create connected, if any.
        target.existingServerId || connectedServerId(config) || undefined,
        Boolean(process.asksPlatformServices && !process.focusGoal),
        !process.reusesOwner,
      );
    case "none":
      throw new Error(`The process ${process.key} starts no run.`);
  }
}

function attemptMode(
  process: CreationProcess,
  target: CreationRunTarget,
): WizardAttemptMode {
  switch (process.key) {
    case "add-server":
      return "join";
    case "add-server-found":
      return "found";
    case "join-on-server":
      return `existing:${target.existingServerId ?? ""}`;
    case "add-use-case":
      return "extend";
    default:
      return "new";
  }
}

export function hasCreationAttempt(
  process: CreationProcess,
  target: CreationRunTarget,
): boolean {
  return hasWizardAttempt(target.stackId ?? "", attemptMode(process, target));
}

function attemptKey(
  process: CreationProcess,
  request: WizardRunRequest,
  target: CreationRunTarget,
): string {
  const stackId = target.stackId ?? "";
  const mode = attemptMode(process, target);
  switch (mode) {
    case "extend":
      // The same request keeps its key (a retry replays the attempt); a changed
      // selection or recommendation gets a new one.
      return mintExtendWizardIdempotencyKey(stackId, JSON.stringify(request));
    case "new":
      return mintStackCreationIdempotencyKey();
    default:
      return mintJoinWizardIdempotencyKey(stackId, mode);
  }
}

/** Ends the attempt, so the next submit is a new run. */
export function forgetCreationAttempt(
  process: CreationProcess,
  target: CreationRunTarget,
  submittedKey?: string,
): void {
  const stackId = target.stackId ?? "";
  switch (process.key) {
    case "add-server":
      clearJoinWizardIdempotencyKeys(stackId);
      break;
    case "add-server-found":
    case "join-on-server":
      if (submittedKey) clearSubmittedJoinWizardIdempotencyKey(submittedKey);
      else clearJoinWizardIdempotencyKeys(stackId);
      break;
    case "add-use-case":
      clearExtendWizardIdempotencyKey(stackId);
      break;
    default:
      clearStackCreationIdempotencyKey();
  }
}

/** A stale tab must review the new choices before it can submit again. */
export const creationCatalogChanges = new EventTarget();

/** The active frame took over the validation message at the affected card. */
export class SetupReviewOpened extends Error {}

/** The server started nothing: nobody said whether Home Assistant is already there. */
function askForHomeAssistant(
  process: CreationProcess,
  message: MessageKey = "wizard.goals.smartHome.originOpen",
): never {
  const review = new CustomEvent("smart-home-origin", {
    cancelable: true,
    detail: { process: process.key, message },
  });
  if (!creationCatalogChanges.dispatchEvent(review)) throw new SetupReviewOpened();
  throw new WizardInputError(tr(message));
}

export async function submitCreationRun(
  process: CreationProcess,
  config: StackConfig,
  target: CreationRunTarget = {},
): Promise<{ run: WizardRunResponse; request: WizardRunRequest }> {
  const request = requestFor(process, config, target);
  const key = attemptKey(process, request, target);
  const run = await createWizardRun(request, key).catch((error: unknown) => {
    type Refusal = { reason_code?: unknown; goal?: unknown; reserved?: unknown; home_assistant_present?: unknown; existing_app_search?: unknown };
    const envelope = parseApiError(error).details as (Refusal & { details?: Refusal }) | undefined;
    const details = envelope?.details?.reason_code ? envelope.details : envelope;
    if (details?.reason_code === "wizard_setup_choices_changed" &&
        (details.goal === "mail" || details.goal === "files")) {
      const review = new CustomEvent("setup", {
        cancelable: true,
        detail: { goal: details.goal, process: process.key, reserved: details.reserved === true },
      });
      if (!creationCatalogChanges.dispatchEvent(review)) throw new SetupReviewOpened();
    }
    // Nothing was created: the person says first which Home Assistant they mean.
    if (details?.reason_code === "existing_home_assistant_undecided")
      askForHomeAssistant(
        process,
        details.home_assistant_present === true
          ? "wizard.goals.smartHome.serverHasOne"
          : details.existing_app_search && details.existing_app_search !== "complete"
            ? "wizard.goals.smartHome.serverUnknown"
            : undefined,
      );
    if (details?.reason_code === "wizard_catalog_unavailable") {
      creationCatalogChanges.dispatchEvent(new Event("unavailable"));
      throw new WizardInputError(tr("wizard.catalog.errorBody"));
    }
    if (details?.reason_code !== "wizard_profile_choices_changed") throw error;
    creationCatalogChanges.dispatchEvent(new Event("change"));
    throw new WizardInputError(tr("wizard.catalog.changed"));
  });
  forgetCreationAttempt(process, target, key);
  emitCreationEvent({ event: "submitted", runId: run.run_id });
  return { run, request };
}

/** Names on the Creation Screen who owns the new deployment (`profile`). */
export const CREATION_OWNER_PARAM = "owner";

/** The Creation Screen for an accepted run; its ledger is the authority from here. */
export function creationScreenHref(
  process: CreationProcess,
  run: {
    run_id?: string;
    kit_deployment_id?: string;
    job_id?: string;
    pairing_job_id?: string;
  },
  name: string,
  options: {
    /**
     * The owner was bootstrapped from the signed-in kombify profile, so the
     * result shows that profile and its passkey setup once the deployment is
     * ready (nothing about it was asked in the wizard).
     */
    ownerFromProfile?: boolean;
  } = {},
): string {
  const params = new URLSearchParams();
  if (process.operation) params.set("operation", process.operation);
  if (run.kit_deployment_id) params.set("stack_id", run.kit_deployment_id);
  // A server that still has to connect answers with its pairing job only.
  const job = run.job_id || run.pairing_job_id;
  if (job) params.set("job_id", job);
  params.set("name", name);
  if (run.pairing_job_id) params.set("pairing_job_id", run.pairing_job_id);
  if (run.run_id) params.set("run_id", run.run_id);
  if (options.ownerFromProfile) params.set(CREATION_OWNER_PARAM, "profile");
  return `/stacks/creating?${params.toString()}`;
}

/**
 * The Creation Screen for an attempt the server already knows: the run its answer
 * names, or else the owner's active run. Null when there is nothing to follow.
 */
export async function creationScreenHrefForConflict(
  process: CreationProcess,
  error: unknown,
  target: CreationRunTarget,
): Promise<string | null> {
  const name = target.stackName ?? "";
  const recovery = parseWizardConflictRecovery(parseApiError(error).details);
  if (recovery.jobId || recovery.pairingJobId) {
    return creationScreenHref(
      process,
      {
        // A new deployment is not the one this page started from.
        kit_deployment_id:
          recovery.stackId ||
          (process.run === "join" ? target.stackId : "") ||
          "",
        job_id: recovery.jobId,
        pairing_job_id: recovery.pairingJobId,
      },
      name,
    );
  }
  const active = await getActiveWizardRun().catch(() => null);
  if (!active || !wizardRunNeedsAttention(active)) return null;
  if (!active.job_id && !active.pairing_job_id) return null;
  return creationScreenHref(process, active, name);
}
