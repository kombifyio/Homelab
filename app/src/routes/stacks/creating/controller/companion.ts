import { tr } from "#lib/i18n.svelte.js";
import { companion } from "#lib/companion/ask.svelte.js";
import { appVersion } from "#lib/config.js";
import {
  buildOperationContextLines,
  createErrorAiHandoverContext,
  type ErrorAiHandoverContext,
  type ErrorAiOperationContext,
} from "#lib/support/error-handover.js";
import type { ViewContextDetails } from "#lib/view-context.js";
import type { Task } from "#lib/wizard/index.js";
import {
  degradedComponentTitle,
  type DegradedCompletion,
  type OperationReferences,
} from "../creation-results.js";
import { failureErrorText } from "./timeline.js";
import type { DegradedComponentView } from "./types.js";

export type OperationContextInput = {
  degradedCompletion: DegradedCompletion | null;
  jobId: string;
  stackId: string;
  leaseId?: string;
  operationRefs: OperationReferences;
  connectedServerId?: string;
  failedTaskId: string;
  degradedComponents: DegradedComponentView[];
};

// Structured operation context for a Companion handoff: identifiers, the
// step it stopped at or the components it completed without, reason codes.
// Only identifiers and codes; the visible error text is sanitized separately.
export function buildOperationContext(
  input: OperationContextInput,
): ErrorAiOperationContext {
  const degraded = input.degradedCompletion !== null;
  return {
    outcome: degraded ? "completed_degraded" : "failed",
    jobId: input.jobId || undefined,
    stackId: input.stackId || undefined,
    leaseId: input.leaseId || undefined,
    serverId:
      input.operationRefs.serverId || input.connectedServerId || undefined,
    agentId: input.operationRefs.agentId,
    failedStep: degraded ? undefined : input.failedTaskId || undefined,
    reasonCodes: [
      ...input.operationRefs.reasonCodes,
      ...input.degradedComponents.map((component) => component.reasonCode),
    ].filter((code, index, all) => code && all.indexOf(code) === index),
    degradedComponents: input.degradedComponents.map((component) => ({
      component: component.component,
      reasonCode: component.reasonCode || undefined,
      stage: component.stage,
      retryable: component.retryable,
      repairStatus: component.repairStatus,
    })),
  };
}

export type ViewContextInput = {
  degradedCompletion: DegradedCompletion | null;
  isComplete: boolean;
  hasFailed: boolean;
  jobState: string;
  stackId: string;
  stackName: string;
  jobType: string;
  operation: ErrorAiOperationContext;
};

// What kombify Cloud's Companion is told about this page while it is embedded:
// the deployment, where the run stands and the ids an agent needs to look it
// up. Ids and codes only; the visible error text stays on the page.
export function buildViewContext(input: ViewContextInput): ViewContextDetails {
  const degraded = input.degradedCompletion !== null;
  const state = input.isComplete
    ? degraded
      ? "creation_degraded"
      : "creation_completed"
    : input.hasFailed
      ? "creation_failed"
      : input.jobState === "waiting"
        ? "creation_waiting"
        : "creation_running";
  return {
    state,
    subject: input.stackId
      ? {
          resourceType: "stackkit_deployment",
          resourceId: input.stackId,
          label: input.stackName,
        }
      : undefined,
    facts: {
      stackId: input.operation.stackId,
      jobId: input.operation.jobId,
      jobType: input.jobType || undefined,
      leaseId: input.operation.leaseId,
      serverId: input.operation.serverId,
      failedStep: input.operation.failedStep,
      reasonCode: input.operation.reasonCodes?.[0],
      outcome:
        state === "creation_failed"
          ? "failed"
          : state === "creation_degraded"
            ? "completed_degraded"
            : state === "creation_completed"
              ? "completed"
              : undefined,
    },
  };
}

export type FailureHandoverInput = {
  failedTask: Task | undefined;
  handoffMissingFailure: boolean;
  failedTaskId: string;
  stackId: string;
  stackName: string;
  jobRetryable: boolean | undefined;
  operation: ErrorAiOperationContext;
  operationRefs: OperationReferences;
};

// The same failure for the host's Companion when this page is embedded in
// kombify Cloud (Homelab's own Companion is not mounted there).
export function buildFailureHandoverContext(
  input: FailureHandoverInput,
): ErrorAiHandoverContext | null {
  const task = input.failedTask;
  if (!task) return null;
  return createErrorAiHandoverContext({
    surface: "stacks.creating",
    title: input.handoffMissingFailure
      ? tr("ui.stacksCreatingCreationProgress.rolloutIncomplete")
      : tr("ui.stacksCreatingCreationProgress.creationFailed"),
    userMessage: failureErrorText(task),
    phase: input.failedTaskId || undefined,
    phaseLabel: task.label,
    resourceId: input.stackId || undefined,
    resourceName: input.stackName || undefined,
    route: window.location.pathname,
    appVersion,
    retryable: input.jobRetryable,
    reasonCode: input.operation.reasonCodes?.[0],
    operation: input.operation,
    incidentEnvelope: input.operationRefs.incidentEnvelope,
  });
}

export function askCompanionWith(
  operation: ErrorAiOperationContext,
  question: string,
): void {
  const facts = buildOperationContextLines(operation);
  companion.ask(facts.length ? `${question}\n\n${facts.join("\n")}` : question);
}

// The failure as the user sees it, handed to the Companion: a failure that
// never reached the backend has no job its tools could read.
export function askCompanionForFailure(
  failedTask: Task | undefined,
  operation: ErrorAiOperationContext,
): void {
  if (failedTask) {
    askCompanionWith(operation, tr("ui.aiHandover.diagnosePrompt"));
  }
}

export function askCompanionForDegraded(
  degradedCompletion: DegradedCompletion | null,
  creationHeaderLabel: string,
  degradedComponents: DegradedComponentView[],
  operation: ErrorAiOperationContext,
): void {
  if (!degradedCompletion) return;
  askCompanionWith(
    operation,
    tr("ui.stacksCreatingCreationDegraded.askCompanionPrompt", {
      operation: creationHeaderLabel,
      components: degradedComponents
        .map((component) => degradedComponentTitle(component.component))
        .join(", "),
    }),
  );
}
