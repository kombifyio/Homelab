import { API_BASE } from "#lib/api/client.js";
import type { ParsedApiError } from "#lib/api/errors.js";
import { HomelabAddressError } from "#lib/api/homelabAddress.js";
import { useCaseAccessBlockedNotice } from "#lib/creation/add-use-cases.svelte.js";
import { useCaseAccessBlockedGoals } from "#lib/creation/use-case-access.js";
import { tr } from "#lib/i18n.svelte.js";
import {
  walletDenialMessage,
  walletDenialOf,
} from "#lib/kombify-wallet/denials.svelte.js";
import { WizardInputError } from "#lib/wizard/wizardRunRequest.js";
import {
  createErrorDetails,
  extractConflictDetails,
  nextStepsOf,
  recordFrom,
  stringField,
  technicalLines,
} from "./error-details.js";

// Refusals of a join whose guidance the backend words; the first two
// change nothing, so the next submit is a new attempt.
export const JOIN_REFUSALS_NOTHING_CHANGED = new Set([
  "wizard_join_multi_node_unsupported",
  "wizard_join_existing_server_requires_running",
]);

export const JOIN_REFUSALS = new Set([
  ...JOIN_REFUSALS_NOTHING_CHANGED,
  "wizard_existing_server_not_admitted",
  "wizard_join_existing_server_resume_unavailable",
]);

export interface CreateErrorPresentation {
  title: string;
  message?: string | null;
  steps?: string[];
  technical?: string[];
  retryable?: boolean;
  changeUnfinished?: boolean;
  conflictStackId?: string | null;
  conflictStackName?: string | null;
  showLoginHint?: boolean;
  forgetAttempt?: boolean;
}

export function classifyCreateFailure(params: {
  error: unknown;
  parsed: ParsedApiError;
  isAuthenticated: boolean;
  attemptedStackName: string;
}): CreateErrorPresentation {
  const { error, parsed, isAuthenticated, attemptedStackName } = params;

  // Check for network errors (Failed to fetch)
  const isNetworkError =
    error instanceof Error &&
    (error.message.includes("Failed to fetch") ||
      error.message.includes("NetworkError") ||
      error.message.includes("net::ERR_CONNECTION_REFUSED"));

  if (error instanceof WizardInputError) {
    // An answer that cannot become a run; its text is already for people.
    return {
      title: tr("wizard.error.input.title"),
      message: error.message,
    };
  }

  if (error instanceof HomelabAddressError) {
    // The answers stay; nothing was created.
    return {
      title: tr("ui.configurationFlow.deploymentFailed"),
      message: error.message,
      technical: technicalLines(parsed),
      retryable: true,
    };
  }

  if (isNetworkError) {
    const apiBase = API_BASE;
    return {
      title: tr("ui.configurationFlow.cannotConnectToBackend"),
      message: tr("wizard.error.network.body"),
      technical: [
        apiBase
          ? tr("ui.configFlow.apiUnreachableAt", { base: apiBase })
          : tr("ui.configFlow.apiUnreachable"),
        tr("ui.configFlow.technicalDetails", {
          value: error instanceof Error ? error.message : String(error),
        }),
      ],
      retryable: true,
    };
  }

  if (!isAuthenticated) {
    return {
      title: tr("ui.configurationFlow.authenticationRequired"),
      message: tr("ui.configurationFlow.youMustBeLoggedIn2"),
      showLoginHint: true,
    };
  }

  if (parsed.isForbidden) {
    const details = createErrorDetails(parsed.details);
    if (details.errorCode === "managed_runtime_feature_disabled") {
      return {
        title:
          details.guidanceTitle ||
          tr("ui.configurationFlow.managedServerIsNotActive"),
        message: details.guidanceBody ?? undefined,
        steps: nextStepsOf(details),
        technical: technicalLines(parsed, parsed.message),
      };
    }
    if (details.guidanceTitle || details.guidanceBody) {
      // Structured denial with user_guidance (e.g. owner_bootstrap_denied):
      // lead with the actionable guidance instead of a generic headline.
      return {
        title:
          details.guidanceTitle || tr("ui.configurationFlow.permissionDenied"),
        message: details.guidanceBody ?? undefined,
        steps: nextStepsOf(details),
        technical: technicalLines(parsed, parsed.message),
      };
    }
    // The backend's own wording and every code stay available, collapsed,
    // to diagnose which gate denied the request (ENTITLEMENTS-
    // ARCHITECTURE.md §13); the explanation itself is in plain language.
    return {
      title: tr("ui.configurationFlow.permissionDenied"),
      message: tr("ui.configurationFlow.youDonTHavePermission"),
      steps: nextStepsOf(details),
      technical: technicalLines(parsed, parsed.message),
    };
  }

  const rawStatus =
    error && typeof error === "object" && "status" in error
      ? (error as { status?: unknown }).status
      : undefined;
  if (parsed.status === 409 || rawStatus === 409) {
    const conflictDetails = createErrorDetails(parsed.details);
    const walletRefusal = walletDenialOf({
      code: conflictDetails.reasonCode ?? undefined,
      details: parsed.details,
    });
    if (conflictDetails.reasonCode === "modern_change_unfinished") {
      // A failed change of a Modern Homelab is finished by its retry on
      // the dashboard before another change starts; nothing changed.
      return {
        title: tr("modernChange.unfinished.title"),
        message: tr("modernChange.unfinished.body"),
        technical: technicalLines(parsed, parsed.message),
        conflictStackId: null,
        conflictStackName: null,
        changeUnfinished: true,
        forgetAttempt: true,
      };
    }
    if (conflictDetails.reasonCode === "wizard_desired_projection_blocked") {
      // The owner decisions are durably saved. A later edited decision is
      // a new request, while this saved request keeps its original key.
      // Access for one use case: said with its name, without codes.
      const accessBlocked = useCaseAccessBlockedGoals(error);
      const notice =
        accessBlocked.length > 0
          ? useCaseAccessBlockedNotice(accessBlocked)
          : null;
      return notice
        ? {
            title: notice.title,
            message: notice.body,
            conflictStackId: null,
            conflictStackName: null,
            forgetAttempt: true,
          }
        : {
            title:
              conflictDetails.guidanceTitle || tr("wizard.error.blocked.title"),
            message:
              conflictDetails.guidanceBody ?? tr("wizard.error.blocked.body"),
            steps: nextStepsOf(conflictDetails),
            technical: technicalLines(parsed, parsed.message),
            conflictStackId: null,
            conflictStackName: null,
            forgetAttempt: true,
          };
    }
    if (
      conflictDetails.reasonCode === "wizard_idempotency_conflict" ||
      conflictDetails.reasonCode === "idempotency_conflict"
    ) {
      // The session's attempt key already completed a DIFFERENT run.
      // Discard it so the next submit mints a fresh key instead of
      // dead-ending every retry on the same 409.
      return {
        title: tr("ui.configurationFlow.aPreviousSubmissionAlreadyCompleted"),
        message: tr("ui.configurationFlow.anEarlierSubmissionFromThis"),
        technical: technicalLines(parsed, parsed.message),
        retryable: true,
        conflictStackId: conflictDetails.stackId || null,
        conflictStackName: null,
        forgetAttempt: true,
      };
    }
    if (JOIN_REFUSALS.has(conflictDetails.reasonCode ?? "")) {
      return {
        title:
          conflictDetails.guidanceTitle ||
          tr("ui.configurationFlow.theBackendRejectedThisStackkit"),
        message: conflictDetails.guidanceBody ?? parsed.message,
        steps: nextStepsOf(conflictDetails),
        technical: technicalLines(parsed, parsed.message),
        conflictStackId: null,
        conflictStackName: null,
        forgetAttempt: JOIN_REFUSALS_NOTHING_CHANGED.has(
          conflictDetails.reasonCode ?? "",
        ),
      };
    }
    if (walletRefusal) {
      // A Wallet refusal (Homelab may not save credentials yet) is not a
      // name conflict: the client already raised the Wallet prompt, and
      // the same answers can be submitted again once it is allowed.
      return {
        title: tr("ui.configurationFlow.deploymentFailed"),
        message: walletDenialMessage(walletRefusal),
        technical: technicalLines(parsed, parsed.message),
        retryable: true,
        conflictStackId: null,
        conflictStackName: null,
      };
    }
    const conflict = extractConflictDetails(error, parsed.details);
    const conflictStackName = conflict.name || attemptedStackName;
    return {
      title: tr("ui.configurationFlow.stackkitDeploymentNameAlreadyExists"),
      message: conflictStackName
        ? tr("ui.configFlow.deploymentNameExists", {
            name: conflictStackName,
          })
        : tr("ui.configurationFlow.theBackendRejectedThisStackkit"),
      technical: technicalLines(parsed, parsed.message),
      conflictStackId: conflict.stackId,
      conflictStackName,
    };
  }

  if (parsed.isValidationError) {
    const validationDetails = createErrorDetails(parsed.details);
    // Field names and the release's own refusal are backend vocabulary:
    // they help support, so they sit in the technical details.
    const fieldMessages = Object.entries(parsed.fieldErrors).map(
      ([field, { message }]) => `${field}: ${message}`,
    );
    const validateError =
      stringField(recordFrom(parsed.details), "validate_error") ||
      stringField(
        recordFrom(recordFrom(parsed.details)?.details),
        "validate_error",
      );
    // Keep the configured goals and attempt key for a corrected submit.
    // The release's refusal is never a successful node-only creation.
    return {
      title:
        validationDetails.guidanceTitle || tr("wizard.error.validation.title"),
      message:
        validationDetails.guidanceBody ?? tr("wizard.error.validation.body"),
      steps: nextStepsOf(validationDetails),
      technical: technicalLines(
        parsed,
        parsed.message,
        ...fieldMessages,
        validationDetails.unfulfilledGoals.length > 0
          ? `${tr("ui.configFlow.pleaseFix")} ${validationDetails.unfulfilledGoals.join(", ")}`
          : "",
        validateError
          ? `${tr("ui.configFlow.stackkitsValidation")} ${validateError}`
          : "",
      ),
    };
  }

  if (parsed.status >= 500) {
    const details = createErrorDetails(parsed.details);
    return {
      title: details.phaseLabel
        ? tr("ui.configFlow.createFailedAt", { phase: details.phaseLabel })
        : tr("ui.configurationFlow.serverError"),
      message:
        details.retryable === false
          ? tr("ui.configurationFlow.retryingIsUnlikelyToHelp")
          : tr("ui.configurationFlow.youCanRetryIfThis"),
      steps: nextStepsOf(details),
      technical: technicalLines(
        parsed,
        tr("ui.configFlow.serverEncountered", {
          status: parsed.status,
          message: parsed.message,
        }),
      ),
      retryable: details.retryable !== false,
    };
  }

  // Anything else is unexpected: say so plainly, keep the original text
  // for support.
  return {
    title: tr("ui.configurationFlow.deploymentFailed"),
    message: tr("ui.configurationFlow.anUnexpectedErrorOccurredPlease"),
    technical: technicalLines(parsed, parsed.message),
    retryable: true,
  };
}
