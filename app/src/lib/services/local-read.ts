/**
 * Validation, scope binding, and human-facing copy mapping for the tokenless
 * Home Assistant local read (`/api/v1/services/{serviceId}/local-read`).
 *
 * Codes and addresses are validated purely in memory and never logged or stored.
 */
import type { CanonicalService } from "#lib/api/services.js";
import { homeChangeRefusalText, parseApiError } from "#lib/api/errors.js";
import { tr, type MessageKey } from "#lib/i18n.svelte.js";

export const LOCAL_READ_URL_MAX = 2048;
export const LOCAL_READ_CODE_MAX = 4096;

const LOCAL_READ_GRANT_TYP = "kombify-ha-read-grant+jwt";
const LOCAL_READ_OFFER_TYP = "kombify-ha-read-offer+jwt";
const BASE64URL_SEGMENT = /^[A-Za-z0-9_-]+$/;

export type LocalReadErrorKind =
  | "consent_ended"
  | "adoption_ended"
  | "paused"
  | "home_only"
  | "not_offered"
  | "connected"
  | "confirm_again"
  | "unproven"
  | "other";

const LOCAL_READ_REASONS: Record<string, MessageKey> = {
  local_read_offer_expired: "ui.localRead.offerExpired",
  local_read_code_invalid: "ui.localRead.reason.codeInvalid",
  home_assistant_identity_unproven: "ui.localRead.reason.identityUnproven",
  home_assistant_instance_changed: "ui.localRead.reason.otherHome",
  local_read_not_offered: "ui.localRead.reason.notOffered",
  local_read_connected: "ui.localRead.reason.connected",
  local_read_other_application: "ui.localRead.reason.otherApplication",
  home_assistant_confirm_again: "ui.expectedEffect.reason.confirmAgain",
  home_assistant_answer_unproven: "ui.expectedEffect.reason.unproven",
  home_assistant_read_paused: "ui.expectedEffect.reason.paused",
  home_assistant_unreachable: "ui.expectedEffect.reason.unreachable",
  read_only_connection_unavailable: "ui.localRead.reason.homeOnly",
  expected_effect_changed: "ui.expectedEffect.reason.changed",
  adoption_consent_missing: "ui.localRead.reason.consentEnded",
  application_not_adopted: "ui.localRead.reason.adoptionEnded",
  household_decision_required: "ui.services.adoptionConsent.ownSignIn",
};

/** Bind ephemeral local-read state and callbacks strictly to owner, tenant, service and session. */
export function localReadBindingKey(scope: {
  authenticated: boolean;
  subject?: string | null;
  tenantId?: string | null;
  orgId?: string | null;
  service: CanonicalService;
  consentEnded?: boolean;
  adoptionEnded?: boolean;
}): string {
  const { service } = scope;
  return JSON.stringify([
    scope.authenticated ? "auth" : "anon",
    scope.subject ?? "",
    scope.tenantId ?? "",
    scope.orgId ?? "",
    service.id,
    service.kit_deployment_id,
    service.server_id ?? "",
    service.service_instance,
    service.runtime_identity?.container_id ?? "",
    service.management_state,
    service.adoption?.consent_given,
    service.adoption?.consent_required,
    scope.consentEnded,
    scope.adoptionEnded,
  ]);
}

/** Matches backend `strings.Join(strings.Fields(code), "")` without logging or mutating external state. */
export function normalizeLocalReadCode(raw: string): string {
  return raw.replace(/\s+/g, "");
}

/** Validate the local Home Assistant address before sending it to Homelab. */
export function validateLocalReadUrl(raw: string): MessageKey | null {
  const trimmed = raw.trim();
  if (!trimmed) return "ui.localRead.error.addressRequired";
  if (trimmed.length > LOCAL_READ_URL_MAX) {
    return "ui.localRead.error.addressInvalid";
  }
  try {
    const parsed = new URL(trimmed);
    if (
      (parsed.protocol !== "http:" && parsed.protocol !== "https:") ||
      !parsed.hostname ||
      parsed.username ||
      parsed.password ||
      parsed.pathname !== "/" ||
      parsed.search ||
      parsed.hash
    ) {
      return "ui.localRead.error.addressInvalid";
    }
    return null;
  } catch {
    return "ui.localRead.error.addressInvalid";
  }
}

function decodeBase64UrlJson(segment: string): Record<string, unknown> | null {
  if (!BASE64URL_SEGMENT.test(segment)) return null;
  const padded = segment
    .replace(/-/g, "+")
    .replace(/_/g, "/")
    .padEnd(Math.ceil(segment.length / 4) * 4, "=");
  try {
    const binary = atob(padded);
    const bytes = Uint8Array.from(binary, (ch) => ch.charCodeAt(0));
    const parsed = JSON.parse(new TextDecoder().decode(bytes)) as unknown;
    return parsed && typeof parsed === "object" && !Array.isArray(parsed)
      ? (parsed as Record<string, unknown>)
      : null;
  } catch {
    return null;
  }
}

/**
 * Inspect only the unverified JWT header in memory so a pasted Home Assistant
 * access token or Homelab offer code is rejected before leaving the browser.
 */
export function validateLocalReadGrantCode(raw: string): MessageKey | null {
  const compact = normalizeLocalReadCode(raw);
  if (!compact) return "ui.localRead.error.answerCodeRequired";
  if (compact.length > LOCAL_READ_CODE_MAX) {
    return "ui.localRead.reason.codeInvalid";
  }
  const parts = compact.split(".");
  if (
    parts.length !== 3 ||
    parts.some((part) => !BASE64URL_SEGMENT.test(part))
  ) {
    return "ui.localRead.error.notGrantCode";
  }
  const header = decodeBase64UrlJson(parts[0] ?? "");
  if (!header) return "ui.localRead.error.notGrantCode";
  if (header.typ === LOCAL_READ_OFFER_TYP) {
    return "ui.localRead.error.pastedOfferCode";
  }
  if (header.typ !== LOCAL_READ_GRANT_TYP || header.alg !== "EdDSA") {
    return "ui.localRead.error.notGrantCode";
  }
  return null;
}

export function localReadReasonCode(cause: unknown): string | null {
  const parsed = parseApiError(cause);
  const code = (parsed.details as { reason_code?: unknown } | null)
    ?.reason_code;
  return typeof code === "string" && code ? code : null;
}

export function localReadErrorKind(cause: unknown): LocalReadErrorKind {
  switch (localReadReasonCode(cause)) {
    case "adoption_consent_missing":
      return "consent_ended";
    case "application_not_adopted":
      return "adoption_ended";
    case "home_assistant_read_paused":
      return "paused";
    case "read_only_connection_unavailable":
      return "home_only";
    case "local_read_offer_expired":
    case "local_read_not_offered":
      return "not_offered";
    case "local_read_connected":
      return "connected";
    case "home_assistant_confirm_again":
      return "confirm_again";
    case "home_assistant_answer_unproven":
      return "unproven";
    default:
      return "other";
  }
}

export function localReadErrorText(cause: unknown): string {
  const refusal = homeChangeRefusalText(cause);
  if (refusal) return refusal;
  const reason = localReadReasonCode(cause);
  if (reason && LOCAL_READ_REASONS[reason]) {
    return tr(LOCAL_READ_REASONS[reason]);
  }
  const parsed = parseApiError(cause);
  if (parsed.status === 400) {
    return tr("ui.localRead.error.addressInvalid");
  }
  if (parsed.isForbidden) {
    return tr("ui.services.adoptionConsent.ownSignIn");
  }
  return parsed.message;
}
