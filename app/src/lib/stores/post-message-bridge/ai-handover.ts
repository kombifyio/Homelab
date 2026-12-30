import { browser } from "$app/env";
import { tr } from "#lib/i18n.svelte.js";
import { sendToPortal, TOOL_ID, type PortalMessage } from "./transport";

const AI_HANDOVER_REQUEST_TIMEOUT_MS = 70_000;
const AI_HANDOVER_ACK_SCHEMA = "kombify.ai-handover-ack.v1";

export type AiErrorHandoverRequest =
  | {
      schema: "kombify.ai-handover.v2";
      targetPanelMode: "server" | "ril" | "ai" | "assistant";
      harnessId: "ril-ops" | "kombify-ai";
      prompt: string;
      errorContext: Record<string, unknown>;
    }
  | {
      schema: "kombify.ai-handover.v1";
      targetPanelMode: "support" | "server" | "ril" | "ai" | "assistant";
      agentId?: "kombify-support";
      harnessId?: "ril-ops" | "kombify-ai" | "support";
      prompt: string;
      errorContext: Record<string, unknown>;
    };

export interface AiErrorHandoverFailure {
  code: string;
  message: string;
  retryable: boolean;
}

export type AiErrorHandoverUpdate =
  | { status: "accepted"; duplicate?: true }
  | { status: "session-ready"; sessionId: string; duplicate?: true }
  | {
      status: "failed";
      error: AiErrorHandoverFailure;
      duplicate?: true;
    };

const pendingAiHandovers = new Map<
  string,
  {
    listeners: Set<(update: AiErrorHandoverUpdate) => void>;
    timeout: ReturnType<typeof setTimeout>;
  }
>();

/**
 * True when an AI handover can actually reach kombify Cloud. Standalone
 * sessions (homelab.kombify.io opened directly) have no parent shell and
 * nothing listens for the fallback event, so callers must not offer the
 * action there.
 */
export function aiErrorHandoverAvailable(): boolean {
  return browser && window.parent !== window;
}

/** Ask the parent kombify Cloud shell to open its AI panel with error context. */
export function requestAiErrorHandover(
  request: AiErrorHandoverRequest,
  onUpdate: (update: AiErrorHandoverUpdate) => void = () => undefined,
): boolean {
  if (!browser) return false;

  const message = buildAiErrorHandoverMessage(request);

  if (window.parent !== window) {
    const correlationId = createAiHandoverCorrelation(message);
    trackAiHandover(correlationId, onUpdate);
    sendToPortal(message);
    return true;
  }

  window.dispatchEvent(
    new CustomEvent("kombify:ai-handover", { detail: message }),
  );
  return false;
}

export function createAiErrorHandoverCorrelation(
  request: AiErrorHandoverRequest,
): string {
  return createAiHandoverCorrelation(buildAiErrorHandoverMessage(request));
}

export function cancelAiErrorHandoverUpdates(
  request: AiErrorHandoverRequest,
  listener: (update: AiErrorHandoverUpdate) => void,
): void {
  const correlationId = createAiErrorHandoverCorrelation(request);
  const pending = pendingAiHandovers.get(correlationId);
  if (!pending) return;
  pending.listeners.delete(listener);
  if (pending.listeners.size > 0) return;
  clearTimeout(pending.timeout);
  pendingAiHandovers.delete(correlationId);
}

function buildAiErrorHandoverMessage(
  request: AiErrorHandoverRequest,
): PortalMessage {
  return {
    type: "ai-handover",
    tool: TOOL_ID,
    schema: request.schema,
    target_panel: "floating",
    target_panel_mode: request.targetPanelMode,
    ...(request.harnessId ? { harness_id: request.harnessId } : {}),
    ...("agentId" in request && request.agentId
      ? { agent_id: request.agentId }
      : {}),
    prompt: request.prompt,
    error_context: stripUndefined(request.errorContext),
  };
}

export function handleAiHandoverAcknowledgement(data: PortalMessage): void {
  if (
    data.tool !== TOOL_ID ||
    data.schema !== AI_HANDOVER_ACK_SCHEMA ||
    (data.handover_schema !== "kombify.ai-handover.v2" &&
      data.handover_schema !== "kombify.ai-handover.v1") ||
    typeof data.correlation_id !== "string"
  ) {
    return;
  }

  const pending = pendingAiHandovers.get(data.correlation_id);
  if (!pending) return;

  const duplicate =
    data.duplicate === true ? ({ duplicate: true } as const) : {};

  if (data.status === "accepted") {
    notifyAiHandoverListeners(pending, { status: "accepted", ...duplicate });
    return;
  }

  if (
    data.status === "session-ready" &&
    typeof data.session_id === "string" &&
    data.session_id.trim().length > 0
  ) {
    completeAiHandover(data.correlation_id, {
      status: "session-ready",
      sessionId: data.session_id.trim(),
      ...duplicate,
    });
    return;
  }

  const failure = parseAiHandoverFailure(data.error);
  if (data.status === "failed" && failure) {
    completeAiHandover(data.correlation_id, {
      status: "failed",
      error: failure,
      ...duplicate,
    });
  }
}

function parseAiHandoverFailure(value: unknown): AiErrorHandoverFailure | null {
  if (!value || typeof value !== "object") return null;
  const candidate = value as Record<string, unknown>;
  if (
    typeof candidate.code !== "string" ||
    typeof candidate.message !== "string" ||
    typeof candidate.retryable !== "boolean"
  ) {
    return null;
  }

  return {
    code: candidate.code.slice(0, 160),
    message: candidate.message.slice(0, 400),
    retryable: candidate.retryable,
  };
}

function trackAiHandover(
  correlationId: string,
  listener: (update: AiErrorHandoverUpdate) => void,
): void {
  const existing = pendingAiHandovers.get(correlationId);
  if (existing) {
    existing.listeners.add(listener);
    return;
  }

  const timeout = setTimeout(() => {
    completeAiHandover(correlationId, {
      status: "failed",
      error: {
        code: "handover_timeout",
        message: tr("ui.postMessageBridge.kombifyAIDidNotConfirm"),
        retryable: true,
      },
    });
  }, AI_HANDOVER_REQUEST_TIMEOUT_MS);
  pendingAiHandovers.set(correlationId, {
    listeners: new Set([listener]),
    timeout,
  });
}

function completeAiHandover(
  correlationId: string,
  update: AiErrorHandoverUpdate,
): void {
  const pending = pendingAiHandovers.get(correlationId);
  if (!pending) return;
  clearTimeout(pending.timeout);
  pendingAiHandovers.delete(correlationId);
  notifyAiHandoverListeners(pending, update);
}

function notifyAiHandoverListeners(
  pending: { listeners: Set<(update: AiErrorHandoverUpdate) => void> },
  update: AiErrorHandoverUpdate,
): void {
  for (const listener of pending.listeners) {
    try {
      listener(update);
    } catch {
      // A rendering callback must not break the authenticated bridge.
    }
  }
}

export function clearPendingAiHandovers(): void {
  for (const pending of pendingAiHandovers.values()) {
    clearTimeout(pending.timeout);
  }
  pendingAiHandovers.clear();
}

function stripUndefined(
  value: Record<string, unknown>,
): Record<string, unknown> {
  return Object.fromEntries(
    Object.entries(value).filter(([, entry]) => entry !== undefined),
  );
}

function createAiHandoverCorrelation(message: PortalMessage): string {
  const canonical = stableStringify(message);
  let first = 0x811c9dc5;
  let second = 0x9e3779b9;
  for (let index = 0; index < canonical.length; index += 1) {
    const char = canonical.charCodeAt(index);
    first = Math.imul(first ^ char, 0x01000193);
    second = Math.imul(second ^ char, 0x85ebca6b);
  }
  return `tsh_${(first >>> 0).toString(16).padStart(8, "0")}${(second >>> 0)
    .toString(16)
    .padStart(8, "0")}`;
}

function stableStringify(value: unknown): string {
  if (value === null || typeof value !== "object") {
    return JSON.stringify(value) ?? "undefined";
  }
  if (Array.isArray(value)) {
    return `[${value.map(stableStringify).join(",")}]`;
  }

  const object = value as Record<string, unknown>;
  return `{${Object.keys(object)
    .sort()
    .map((key) => `${JSON.stringify(key)}:${stableStringify(object[key])}`)
    .join(",")}}`;
}
