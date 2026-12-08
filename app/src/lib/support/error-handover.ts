import { appVersion } from "#lib/config.js";
import {
  incidentResourceId,
  readIncidentEnvelope,
  type IncidentEnvelope,
} from "#lib/support/incident-envelope.js";
import { ERROR_TROUBLESHOOTING } from "#lib/wizard/provider-errors.js";
import { DEFAULT_TASKS, RUNTIME_TASKS } from "#lib/wizard/task-status.js";

export const ERROR_AI_HANDOVER_SCHEMA = "kombify.error-handover.v1";
export const AI_HANDOVER_SCHEMA = "kombify.ai-handover.v1";
export const AI_HANDOVER_SCHEMA_V2 = "kombify.ai-handover.v2";
export const HOMELAB_FACTORY_HARNESS_ID = "ril-ops";
export const SUPPORT_AGENT_ID = "kombify-support";

export type ErrorAiSource = "kombify-homelab";
export type ErrorAiPanelMode = "assistant" | "support" | "ril" | "server";

export interface ErrorAiHandoverContext {
  schema: typeof ERROR_AI_HANDOVER_SCHEMA;
  source: ErrorAiSource;
  surface: string;
  title: string;
  userMessage: string;
  occurredAt: string;
  status?: number;
  code?: string;
  errorCode?: string;
  action?: string;
  phase?: string;
  phaseLabel?: string;
  requestId?: string;
  resourceId?: string;
  resourceName?: string;
  route?: string;
  appVersion?: string;
  appCommit?: string;
  retryable?: boolean;
  reasonCode?: string;
  providerId?: string;
  capability?: string;
  missingFeatures?: string[];
  requiredFeatures?: string[];
  /** Structured operation context; optional so v1 consumers stay compatible. */
  operation?: ErrorAiOperationContext;
  incidentEnvelope?: IncidentEnvelope;
}

/**
 * The long-running operation behind the error: identifiers, the step it
 * stopped at or the components it completed without, and reason codes. Only
 * plain identifiers and codes; never credentials, certificates or raw output.
 */
export interface ErrorAiOperationContext {
  outcome?: "failed" | "completed_degraded";
  jobId?: string;
  stackId?: string;
  leaseId?: string;
  serverId?: string;
  agentId?: string;
  failedStep?: string;
  reasonCodes?: string[];
  degradedComponents?: ErrorAiDegradedComponent[];
}

export interface ErrorAiDegradedComponent {
  component: string;
  reasonCode?: string;
  stage?: string;
  retryable?: boolean;
  repairStatus?: string;
}

interface CreateErrorAiHandoverContextInput extends Partial<
  Omit<ErrorAiHandoverContext, "schema" | "source">
> {
  surface: string;
  title: string;
  userMessage: string;
}

const MAX_TEXT_LENGTH = 1_200;
const MAX_FIELD_LENGTH = 160;

function cleanText(value: unknown, maxLength = MAX_TEXT_LENGTH): string {
  if (typeof value !== "string") return "";
  const cleaned = Array.from(value)
    .map((char) => {
      const code = char.charCodeAt(0);
      return code <= 8 ||
        code === 11 ||
        code === 12 ||
        (code >= 14 && code <= 31) ||
        code === 127
        ? " "
        : char;
    })
    .join("")
    .replace(/[ \t]+/g, " ")
    .trim();
  if (cleaned.length <= maxLength) return cleaned;
  return `${cleaned.slice(0, maxLength - 3)}...`;
}

function cleanOptionalText(value: unknown, maxLength = MAX_FIELD_LENGTH) {
  const cleaned = cleanText(value, maxLength);
  return cleaned || undefined;
}

function cleanStatus(value: unknown): number | undefined {
  if (typeof value !== "number" || !Number.isFinite(value)) return undefined;
  return Math.trunc(value);
}

function cleanStringArray(value: unknown): string[] | undefined {
  if (!Array.isArray(value)) return undefined;
  const cleaned = value
    .map((item) => cleanOptionalText(item))
    .filter((item): item is string => Boolean(item));
  return cleaned.length > 0 ? cleaned : undefined;
}

const MAX_DEGRADED_COMPONENTS = 10;

function cleanDegradedComponents(
  value: unknown,
): ErrorAiDegradedComponent[] | undefined {
  if (!Array.isArray(value)) return undefined;
  const cleaned = value
    .slice(0, MAX_DEGRADED_COMPONENTS)
    .flatMap((item): ErrorAiDegradedComponent[] => {
      if (!item || typeof item !== "object") return [];
      const record = item as Record<string, unknown>;
      const component = cleanOptionalText(record.component);
      if (!component) return [];
      return [
        {
          component,
          reasonCode: cleanOptionalText(record.reasonCode),
          stage: cleanOptionalText(record.stage),
          retryable:
            typeof record.retryable === "boolean"
              ? record.retryable
              : undefined,
          repairStatus: cleanOptionalText(record.repairStatus),
        },
      ];
    });
  return cleaned.length > 0 ? cleaned : undefined;
}

function cleanOperationContext(
  value: unknown,
): ErrorAiOperationContext | undefined {
  if (!value || typeof value !== "object") return undefined;
  const input = value as Record<string, unknown>;
  const operation: ErrorAiOperationContext = {
    outcome: knownOperationOutcome(input.outcome),
    jobId: cleanOptionalText(input.jobId),
    stackId: cleanOptionalText(input.stackId),
    leaseId: cleanOptionalText(input.leaseId),
    serverId: cleanOptionalText(input.serverId),
    agentId: cleanOptionalText(input.agentId),
    failedStep: cleanOptionalText(input.failedStep),
    reasonCodes: cleanStringArray(input.reasonCodes),
    degradedComponents: cleanDegradedComponents(input.degradedComponents),
  };
  return Object.values(operation).some((field) => field !== undefined)
    ? operation
    : undefined;
}

function knownOperationOutcome(
  value: unknown,
): ErrorAiOperationContext["outcome"] {
  return value === "failed" || value === "completed_degraded"
    ? value
    : undefined;
}

export function createErrorAiHandoverContext(
  input: CreateErrorAiHandoverContextInput,
): ErrorAiHandoverContext {
  return normalizeErrorAiHandoverContext({
    ...input,
    schema: ERROR_AI_HANDOVER_SCHEMA,
    source: "kombify-homelab",
    occurredAt: input.occurredAt || new Date().toISOString(),
  });
}

export function normalizeErrorAiHandoverContext(
  input: ErrorAiHandoverContext,
): ErrorAiHandoverContext {
  return {
    schema: ERROR_AI_HANDOVER_SCHEMA,
    source: "kombify-homelab",
    surface: cleanText(input.surface, MAX_FIELD_LENGTH) || "unknown",
    title: cleanText(input.title, MAX_FIELD_LENGTH) || "Platform error",
    userMessage:
      cleanText(input.userMessage) || "The platform surfaced an error.",
    occurredAt:
      cleanOptionalText(input.occurredAt, MAX_FIELD_LENGTH) ||
      new Date().toISOString(),
    status: cleanStatus(input.status),
    code: cleanOptionalText(input.code),
    errorCode: cleanOptionalText(input.errorCode),
    action: cleanOptionalText(input.action),
    phase: cleanOptionalText(input.phase),
    phaseLabel: cleanOptionalText(input.phaseLabel),
    requestId: cleanOptionalText(input.requestId),
    resourceId: cleanOptionalText(input.resourceId),
    resourceName: cleanOptionalText(input.resourceName),
    route: cleanOptionalText(input.route, 240),
    appVersion: cleanOptionalText(input.appVersion),
    appCommit: cleanOptionalText(input.appCommit),
    retryable:
      typeof input.retryable === "boolean" ? input.retryable : undefined,
    reasonCode: cleanOptionalText(input.reasonCode),
    providerId: cleanOptionalText(input.providerId),
    capability: cleanOptionalText(input.capability),
    missingFeatures: cleanStringArray(input.missingFeatures),
    requiredFeatures: cleanStringArray(input.requiredFeatures),
    operation: cleanOperationContext(input.operation),
    incidentEnvelope: readIncidentEnvelope({
      incidentEnvelope: input.incidentEnvelope,
      serverId: input.operation?.serverId ?? input.incidentEnvelope?.serverId,
    }),
  };
}
/** Fact lines for the operation context, shared by every handover prompt. */
export function buildOperationContextLines(
  operation: ErrorAiOperationContext | undefined,
): string[] {
  const context = cleanOperationContext(operation);
  if (!context) return [];
  const lines: string[] = [];
  const facts: Array<[string, string | undefined]> = [
    ["Operation outcome", context.outcome],
    ["Job ID", context.jobId],
    ["Stack ID", context.stackId],
    ["Lease ID", context.leaseId],
    ["Server ID", context.serverId],
    ["Runtime agent ID", context.agentId],
    ["Failed step", context.failedStep],
    ["Reason codes", context.reasonCodes?.join(", ")],
  ];
  for (const [label, value] of facts) {
    if (value) lines.push(`${label}: ${value}`);
  }
  for (const component of context.degradedComponents ?? []) {
    const parts = [
      component.reasonCode && `reason ${component.reasonCode}`,
      component.stage && `stage ${component.stage}`,
      component.retryable !== undefined && `retryable ${component.retryable}`,
      component.repairStatus && `repair ${component.repairStatus}`,
    ].filter(Boolean);
    lines.push(
      `Degraded component: ${component.component}${parts.length ? ` (${parts.join(", ")})` : ""}`,
    );
  }
  return lines;
}

const diagnosticCodes = new Set([
  "bad_request",
  "cloud_link_email_unverified",
  "cloud_link_missing",
  "cloud_profile_email_missing",
  "conflict",
  "demo_account",
  "demo_account_restricted",
  "entitlement_required",
  "feature_check_failed",
  "feature_checker_unavailable",
  "forbidden",
  "internal_error",
  "managed_provider_unsupported",
  "managed_runtime_budget_exhausted",
  "managed_runtime_capacity_exceeded",
  "managed_runtime_feature_disabled",
  "method_not_allowed",
  "missing_entitlement",
  "native_admission_conflict",
  "native_admission_outcome_unconfirmed",
  "not_found",
  "operation_failed",
  "owner_bootstrap_denied",
  "owner_bootstrap_mode_invalid",
  "owner_email_missing",
  "owner_source_invalid",
  "provider_control_not_activated",
  "provider_custody_reconciliation_required",
  "provider_unavailable",
  "rate_limited",
  "recovery_material_unavailable",
  "required_feature_disabled",
  "service_unavailable",
  "timeout",
  "unauthorized",
  "validation_error",
  "vdc-5-1051",
  "vdc-5-1091",
  "wizard_desired_projection_blocked",
]);
const diagnosticCapabilities = new Set([
  "homelab.managed.runtime",
  "homelab.managed.runtime.centron",
  "homelab.managed.runtime.cloudkit",
  "homelab.managed.runtime.ionos",
  "homelab.servers.reach.paperwork-sign-in",
  "use-case-access",
]);
const diagnosticProviders = new Set([
  "centron",
  "centron-managed",
  "ionos",
  "ionos-managed",
]);
const diagnosticPhases = new Set([
  ...DEFAULT_TASKS.map((task) => task.id),
  ...RUNTIME_TASKS.map((task) => task.id),
  "demo_account_guard",
  "owner_bootstrap",
]);

function fixedDiagnosticValue(values: ReadonlySet<string>, value: unknown) {
  return typeof value === "string" && values.has(value) ? value : undefined;
}

function fixedDiagnosticCode(value: unknown) {
  if (typeof value !== "string" || !/^[a-zA-Z0-9_-]+$/u.test(value)) return;
  const code = value.toLowerCase();
  if (diagnosticCodes.has(code) || Object.hasOwn(ERROR_TROUBLESHOOTING, code)) {
    return value;
  }
}

export function errorHandoverForTransport(
  input: ErrorAiHandoverContext,
  localizedTitle: string,
  localizedPrompt: string,
): ErrorAiHandoverContext {
  const operation = {
    outcome: knownOperationOutcome(input.operation?.outcome),
    jobId: incidentResourceId(input.operation?.jobId),
    stackId: incidentResourceId(input.operation?.stackId),
    leaseId: incidentResourceId(input.operation?.leaseId),
  };
  const surface = [
    "stacks.create",
    "stacks.creating",
    "guard-reach-paperwork-sign-in",
  ].includes(input.surface)
    ? input.surface
    : "homelab";
  const status = cleanStatus(input.status);
  return {
    schema: ERROR_AI_HANDOVER_SCHEMA,
    source: "kombify-homelab",
    surface,
    title: localizedTitle,
    userMessage: localizedPrompt,
    occurredAt: new Date().toISOString(),
    status:
      status !== undefined && status >= 400 && status <= 599
        ? status
        : undefined,
    reasonCode: fixedDiagnosticCode(input.reasonCode),
    errorCode: fixedDiagnosticCode(input.errorCode),
    code: fixedDiagnosticCode(input.code),
    capability: fixedDiagnosticValue(diagnosticCapabilities, input.capability),
    providerId: fixedDiagnosticValue(diagnosticProviders, input.providerId),
    phase: fixedDiagnosticValue(diagnosticPhases, input.phase),
    appVersion: input.appVersion === appVersion ? appVersion : undefined,
    requestId: incidentResourceId(input.requestId),
    resourceId: incidentResourceId(input.resourceId),
    retryable:
      typeof input.retryable === "boolean" ? input.retryable : undefined,
    operation: Object.values(operation).some((value) => value !== undefined)
      ? operation
      : undefined,
    incidentEnvelope: readIncidentEnvelope({
      incidentEnvelope: input.incidentEnvelope,
      serverId: input.operation?.serverId ?? input.incidentEnvelope?.serverId,
    }),
  };
}
