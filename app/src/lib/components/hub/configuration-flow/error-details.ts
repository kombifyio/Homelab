import type { ParsedApiError } from "#lib/api/errors.js";
import { appCommit, appVersion } from "#lib/config.js";
import { tr } from "#lib/i18n.svelte.js";
import {
  createErrorAiHandoverContext,
  type ErrorAiHandoverContext,
} from "#lib/support/error-handover.js";
import { normalizeServerOutcome } from "#lib/support/server-outcome.js";

export function recordFrom(value: unknown): Record<string, unknown> | null {
  return value && typeof value === "object"
    ? (value as Record<string, unknown>)
    : null;
}

export function stringField(
  record: Record<string, unknown> | null,
  field: string,
): string | null {
  const value = record?.[field];
  return typeof value === "string" && value.trim() ? value : null;
}

export function stringArrayField(
  record: Record<string, unknown> | null,
  field: string,
): string[] {
  const value = record?.[field];
  if (!Array.isArray(value)) return [];
  return value
    .filter((item): item is string => typeof item === "string")
    .map((item) => item.trim())
    .filter(Boolean);
}

export function extractConflictDetails(error: unknown, details: unknown) {
  const errorDetails =
    error && typeof error === "object" && "details" in error
      ? (error as { details?: unknown }).details
      : undefined;
  for (const candidate of [details, errorDetails]) {
    const direct = recordFrom(candidate);
    const nested = recordFrom(direct?.details);
    const record = nested || direct;
    const stackId = stringField(record, "stack_id");
    const name = stringField(record, "name");
    if (stackId || name) {
      return { stackId, name };
    }
  }
  return { stackId: null, name: null };
}

export function createErrorDetails(details: unknown) {
  const direct = recordFrom(details);
  const nested = recordFrom(direct?.details);
  const record = nested || direct;
  const userGuidance = recordFrom(record?.user_guidance);
  const normalizedOutcome = normalizeServerOutcome(record);
  return {
    phase: stringField(record, "phase"),
    phaseLabel: stringField(record, "phase_label"),
    errorCode: stringField(record, "error_code"),
    reasonCode: stringField(record, "reason_code"),
    providerId: stringField(record, "provider_id"),
    capability: stringField(record, "capability"),
    remediation: stringField(record, "remediation"),
    guidanceTitle: stringField(userGuidance, "title"),
    guidanceBody: stringField(userGuidance, "body"),
    nextSteps:
      normalizedOutcome?.userGuidance?.nextSteps.map((step) => step.label) ??
      stringArrayField(userGuidance, "next_steps"),
    requiredFeatures: stringArrayField(record, "required_features"),
    missingFeatures: stringArrayField(record, "missing_features"),
    unfulfilledGoals: stringArrayField(record, "unfulfilled_goals"),
    stackId: stringField(record, "stack_id"),
    requestId: stringField(record, "request_id"),
    retryable:
      typeof record?.retryable === "boolean" ? record.retryable : undefined,
  };
}

/** What the server told the person to do next, as a short list. */
export function nextStepsOf(details: ReturnType<typeof createErrorDetails>) {
  if (details.nextSteps.length > 0) return details.nextSteps;
  return details.remediation ? [details.remediation] : [];
}

/**
 * The raw codes and diagnostics for the collapsed technical details, one per
 * line. `extra` leads (the backend's own wording, a field list).
 */
export function technicalLines(
  parsed: ParsedApiError,
  ...extra: (string | null | undefined)[]
): string[] {
  const details = createErrorDetails(parsed.details);
  const lines = extra.flatMap((line) => (line?.trim() ? [line.trim()] : []));
  if (details.phaseLabel) {
    lines.push(tr("ui.configFlow.step", { value: details.phaseLabel }));
  }
  if (details.errorCode) {
    lines.push(tr("ui.configFlow.errorCode", { value: details.errorCode }));
  }
  if (details.reasonCode) {
    lines.push(tr("ui.configFlow.reason", { value: details.reasonCode }));
  }
  if (details.providerId) {
    lines.push(tr("ui.configFlow.provider", { value: details.providerId }));
  }
  if (details.missingFeatures.length > 0) {
    lines.push(
      tr("ui.configFlow.missingFeatures", {
        value: details.missingFeatures.join(", "),
      }),
    );
  }
  if (details.requiredFeatures.length > 0) {
    lines.push(
      tr("ui.configFlow.requiredFeatures", {
        value: details.requiredFeatures.join(", "),
      }),
    );
  }
  if (details.capability) {
    lines.push(tr("ui.configFlow.capability", { value: details.capability }));
  }
  if (details.stackId) {
    lines.push(tr("ui.configFlow.stackId", { value: details.stackId }));
  }
  if (details.requestId) {
    lines.push(tr("ui.configFlow.requestId", { value: details.requestId }));
  }
  if (parsed.status > 0) lines.push(`HTTP ${parsed.status}`);
  return lines;
}

export function currentRoute(): string {
  if (typeof window === "undefined") return "/stacks/new";
  return `${window.location.pathname}${window.location.search}`;
}

export function buildCreateErrorHandover(
  parsed: ParsedApiError,
  attemptedStackName: string,
  state: {
    deployError: string | null;
    deployErrorMessage: string | null;
    deployErrorTechnical: string | null;
    showLoginHint: boolean;
    conflictStackId: string | null;
    conflictStackName: string | null;
  },
): ErrorAiHandoverContext | null {
  if (!state.deployError || state.showLoginHint) return null;

  const details = createErrorDetails(parsed.details);
  return createErrorAiHandoverContext({
    surface: "stacks.create",
    title: state.deployError,
    userMessage: [state.deployErrorMessage, state.deployErrorTechnical]
      .filter(Boolean)
      .join("\n"),
    status: parsed.status,
    code: details.errorCode ?? undefined,
    errorCode: details.errorCode ?? undefined,
    action: "create_stack",
    phase: details.phase ?? undefined,
    phaseLabel: details.phaseLabel ?? undefined,
    requestId: details.requestId ?? undefined,
    resourceId: state.conflictStackId || details.stackId || undefined,
    resourceName: state.conflictStackName || attemptedStackName,
    route: currentRoute(),
    appVersion,
    appCommit,
    retryable: details.retryable,
    reasonCode: details.reasonCode ?? undefined,
    incidentEnvelope: parsed.outcome?.incidentEnvelope,
    providerId: details.providerId ?? undefined,
    capability: details.capability ?? undefined,
    missingFeatures: details.missingFeatures,
    requiredFeatures: details.requiredFeatures,
  });
}
