/**
 * Canonical, render-facing model for kombify server-lifecycle outcomes.
 *
 * The binding ENTITLEMENTS-ARCHITECTURE.md §13 requires every denial / blocked /
 * degraded / pending state to carry one structured envelope (error_code,
 * reason_code, retryable, user_guidance{title,body,next_steps}, ...). This module
 * is the single frontend representation of that envelope. It normalizes whatever
 * the backend sends (snake_case today, camelCase tolerated), bridges to the
 * existing AI-handover context, and — until the backend emits full guidance for
 * every action — synthesizes actionable guidance from the reason code via the
 * provider-error troubleshooting map.
 */

import {
  createErrorAiHandoverContext,
  type ErrorAiHandoverContext,
} from "#lib/support/error-handover.js";
import {
  readIncidentEnvelope,
  type IncidentEnvelope,
} from "#lib/support/incident-envelope.js";
import { readsServerText } from "#lib/support/server-text.js";
import { getTroubleshootingForError } from "#lib/wizard/provider-errors.js";
import type { StackLatestFailure } from "#lib/api/stacks.js";

import { tr } from "#lib/i18n.svelte.js";
export type ServerOutcomeStatus =
  | "available"
  | "disabled"
  | "blocked"
  | "pending"
  | "degraded"
  | "failed";

export type GuidanceStepKind =
  | "note"
  | "link"
  | "external"
  | "retry"
  | "connect"
  | "handoff"
  | "open-oneliner";

export interface GuidanceStep {
  id: string;
  label: string;
  kind: GuidanceStepKind;
  href?: string;
  description?: string;
}

export interface UserGuidance {
  title: string;
  body: string;
  nextSteps: GuidanceStep[];
}

export interface ServerOutcome {
  status: ServerOutcomeStatus;
  errorCode?: string;
  reasonCode?: string;
  capability?: string;
  providerId?: string;
  requiredFeatures?: string[];
  missingFeatures?: string[];
  retryable: boolean;
  userGuidance?: UserGuidance;
  remediation?: string;
  providerDiagnostics?: Record<string, unknown>;
  supportContext?: Record<string, unknown>;
  occurredAt?: string;
  requestId?: string;
  incidentEnvelope?: IncidentEnvelope;
}

const OUTCOME_STATUSES: readonly ServerOutcomeStatus[] = [
  "available",
  "disabled",
  "blocked",
  "pending",
  "degraded",
  "failed",
];

/** A non-`available` outcome is something the user must be told about. */
export function isActionableOutcome(
  outcome: ServerOutcome | null | undefined,
): outcome is ServerOutcome {
  return !!outcome && outcome.status !== "available";
}

function asRecord(value: unknown): Record<string, unknown> | null {
  if (typeof value !== "object" || value === null || Array.isArray(value)) {
    return null;
  }
  return value as Record<string, unknown>;
}

function readString(
  source: Record<string, unknown>,
  ...keys: string[]
): string | undefined {
  for (const key of keys) {
    const value = source[key];
    if (typeof value === "string" && value.trim() !== "") return value;
  }
  return undefined;
}

function readStringArray(
  source: Record<string, unknown>,
  ...keys: string[]
): string[] | undefined {
  for (const key of keys) {
    const value = source[key];
    if (Array.isArray(value)) {
      const cleaned = value.filter(
        (item): item is string =>
          typeof item === "string" && item.trim() !== "",
      );
      if (cleaned.length > 0) return cleaned;
    }
  }
  return undefined;
}

function readStatus(value: unknown): ServerOutcomeStatus | undefined {
  if (
    typeof value === "string" &&
    (OUTCOME_STATUSES as readonly string[]).includes(value)
  ) {
    return value as ServerOutcomeStatus;
  }
  return undefined;
}

function readGuidance(value: unknown): UserGuidance | undefined {
  const record = asRecord(value);
  if (!record) return undefined;
  const title = readString(record, "title") ?? "";
  const body = readString(record, "body") ?? "";
  const rawSteps = record["next_steps"] ?? record["nextSteps"];
  const steps: GuidanceStep[] = [];
  if (Array.isArray(rawSteps)) {
    rawSteps.forEach((step, index) => {
      if (typeof step === "string" && step.trim() !== "") {
        steps.push({ id: `step-${index}`, label: step, kind: "note" });
        return;
      }
      const stepRecord = asRecord(step);
      if (!stepRecord) return;
      const label = readString(stepRecord, "label", "text");
      if (!label) return;
      steps.push({
        id: readString(stepRecord, "id") ?? `step-${index}`,
        label,
        kind:
          (readString(stepRecord, "kind") as GuidanceStepKind | undefined) ??
          "note",
        href: readString(stepRecord, "href"),
        description: readString(stepRecord, "description"),
      });
    });
  }
  if (!title && !body && steps.length === 0) return undefined;
  return { title, body, nextSteps: steps };
}

/**
 * Tolerant reader for a structured outcome envelope. Returns `null` when `raw`
 * carries no recognizable outcome fields (so callers can distinguish "no
 * outcome" from "malformed outcome"). When it IS an outcome, missing/invalid
 * fields fail closed: unknown `status` -> `failed`, missing `retryable` -> false.
 */
export function normalizeServerOutcome(raw: unknown): ServerOutcome | null {
  const record = asRecord(raw);
  if (!record) return null;

  const status = readStatus(record["status"]);
  const reasonCode = readString(record, "reason_code", "reasonCode");
  const errorCode = readString(record, "error_code", "errorCode");
  const incidentEnvelope = readIncidentEnvelope(record);
  const guidance = readGuidance(
    record["user_guidance"] ?? record["userGuidance"],
  );

  // Not an outcome envelope, just some other details object.
  if (!status && !reasonCode && !errorCode && !guidance && !incidentEnvelope)
    return null;

  const retryableRaw = record["retryable"];

  return {
    status: status ?? "failed",
    errorCode,
    incidentEnvelope,
    reasonCode,
    capability: readString(record, "capability"),
    providerId: readString(record, "provider_id", "providerId"),
    requiredFeatures: readStringArray(
      record,
      "required_features",
      "requiredFeatures",
    ),
    missingFeatures: readStringArray(
      record,
      "missing_features",
      "missingFeatures",
    ),
    retryable: typeof retryableRaw === "boolean" ? retryableRaw : false,
    userGuidance: guidance,
    remediation: readString(record, "remediation"),
    providerDiagnostics:
      asRecord(
        record["provider_diagnostics"] ?? record["providerDiagnostics"],
      ) ?? undefined,
    supportContext:
      asRecord(record["support_context"] ?? record["supportContext"]) ??
      undefined,
    occurredAt: readString(record, "occurred_at", "occurredAt"),
    requestId: readString(record, "request_id", "requestId"),
  };
}

/**
 * Resolve the guidance to render. Backend guidance wins; otherwise synthesize
 * from the reason/error code via the shared troubleshooting map so even a bare
 * `{status, reasonCode}` outcome renders an actionable panel.
 */
export function resolveGuidance(outcome: ServerOutcome): UserGuidance {
  if (
    outcome.userGuidance &&
    (outcome.userGuidance.title || outcome.userGuidance.body)
  ) {
    return outcome.userGuidance;
  }
  const key =
    outcome.reasonCode ?? outcome.errorCode ?? outcome.remediation ?? "";
  const troubleshooting = getTroubleshootingForError(key);
  return {
    title: troubleshooting.message,
    // The server's remediation is an English sentence.
    body:
      (readsServerText() ? outcome.remediation : undefined) ??
      troubleshooting.details,
    nextSteps: troubleshooting.steps.map((step, index) => ({
      id: `fallback-${index}`,
      label: step,
      kind: "note" as const,
    })),
  };
}

/**
 * Bridge a ServerOutcome into the existing AI-handover context so the
 * "Ask kombify AI" button keeps working unchanged.
 */
export function toAiHandoverContext(
  outcome: ServerOutcome,
  context: {
    surface: string;
    resourceId?: string;
    resourceName?: string;
    route?: string;
  },
): ErrorAiHandoverContext {
  const guidance = resolveGuidance(outcome);
  return createErrorAiHandoverContext({
    surface: context.surface,
    title: guidance.title,
    userMessage: guidance.body,
    resourceId: context.resourceId,
    resourceName: context.resourceName,
    route: context.route,
    errorCode: outcome.errorCode,
    reasonCode: outcome.reasonCode,
    capability: outcome.capability,
    providerId: outcome.providerId,
    retryable: outcome.retryable,
    requiredFeatures: outcome.requiredFeatures,
    missingFeatures: outcome.missingFeatures,
    requestId: outcome.requestId,
    incidentEnvelope: outcome.incidentEnvelope,
    occurredAt: outcome.occurredAt,
  });
}

/**
 * Map the bespoke `stackLatestFailure` (already surfaced by the operations
 * endpoint) into a ServerOutcome, synthesizing guidance from its reason text.
 * This is what lets the dashboard render the already-plumbed failure with a
 * structured panel before the backend emits the full envelope.
 */
/**
 * How the dashboard would dispatch a retry for this failure, or null when it
 * cannot. This is the single authority for both the retry step's visibility
 * and the call the dashboard makes, so the two can never disagree.
 *
 * The lease dimension is what makes a bare type insufficient: the rollout
 * retry endpoint only accepts a deploy source job (pkg/orchestrator/
 * rollout_retry.go), so a provision that already minted a lease and then
 * failed has no safe automatic re-run - re-provisioning would strand the
 * lease it already paid for. A failed teardown or update has no retry at all.
 */
export type RetryDispatch =
  | { kind: "rollout"; sourceJobId: string; leaseId?: string }
  | { kind: "provision" }
  | { kind: "deploy" }
  | { kind: "remote_enrollment" };

export type LatestFailureOutcomeContext = {
  serverProvisioningMode?: string;
  connectedServers?: number;
};

export type RetryDispatchSource = Pick<
  StackLatestFailure,
  "job_id" | "type" | "lease_id"
> & { retryable?: boolean };

export function retryDispatchFor(
  failure: RetryDispatchSource,
  options?: { modern?: boolean },
): RetryDispatch | null {
  if (failure.retryable === false) return null;
  const type = (failure.type ?? "").trim().toLowerCase();
  const leaseId = failure.lease_id?.trim() || undefined;
  if (type === "deploy") {
    // A Modern deploy retries on the recorded servers even when neither of
    // them was rented, so the call is retry-rollout and not a fresh deploy.
    if (leaseId || options?.modern) {
      return { kind: "rollout", sourceJobId: failure.job_id, leaseId };
    }
    return { kind: "deploy" };
  }
  if (type === "provision" && !leaseId) return { kind: "provision" };
  if (type === "remote_enrollment") return { kind: "remote_enrollment" };
  return null;
}

function retryStepLabel(
  failure: StackLatestFailure,
  context?: LatestFailureOutcomeContext,
): string {
  const type = (failure.type ?? "").trim().toLowerCase();
  if (type === "remote_enrollment") {
    return tr("ui.serverOutcome.retrySsh");
  }
  const connectRemoteStackKitReady =
    context?.serverProvisioningMode === "connect-remote" &&
    (context.connectedServers ?? 0) > 0 &&
    (type === "provision" || type === "deploy");
  if (connectRemoteStackKitReady) {
    return type === "deploy"
      ? tr("ui.serverOutcome.continueOnConnected")
      : tr("ui.serverOutcome.continuePrepOnConnected");
  }
  return tr("ui.serverOutcome.restartRollout");
}

export function failureIsRetryable(failure: StackLatestFailure): boolean {
  return retryDispatchFor(failure) !== null;
}

export function outcomeFromLatestFailure(
  failure: StackLatestFailure,
  context?: LatestFailureOutcomeContext,
): ServerOutcome {
  const combined = [failure.reason, failure.message, failure.error]
    .filter((part): part is string => typeof part === "string" && part !== "")
    .join("\n");
  const troubleshooting = getTroubleshootingForError(combined);
  const body = failure.runtime_ip
    ? `${troubleshooting.details} (Server: ${failure.runtime_ip})`
    : troubleshooting.details;

  const nextSteps: GuidanceStep[] = troubleshooting.steps.map(
    (step, index) => ({
      id: `failure-step-${index}`,
      label: step,
      kind: "note" as const,
    }),
  );
  const retryable = failureIsRetryable(failure);
  if (retryable) {
    nextSteps.push({
      id: "failure-retry",
      label: retryStepLabel(failure, context),
      kind: "retry",
    });
  }

  const diagnostics: Record<string, unknown> = {};
  if (failure.target_bootstrap)
    diagnostics.target_bootstrap = failure.target_bootstrap;
  if (failure.runtime_diagnostics)
    diagnostics.runtime_diagnostics = failure.runtime_diagnostics;
  if (failure.job_id) diagnostics.job_id = failure.job_id;
  if (failure.step) diagnostics.step = failure.step;

  return {
    status: "failed",
    incidentEnvelope: readIncidentEnvelope(failure),
    reasonCode: failure.reason,
    capability: "homelab.managed.runtime",
    retryable,
    userGuidance: {
      title: troubleshooting.message,
      body,
      nextSteps,
    },
    providerDiagnostics:
      Object.keys(diagnostics).length > 0 ? diagnostics : undefined,
    occurredAt: failure.updated_at ?? failure.created_at,
  };
}
