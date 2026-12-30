import {
  normalizeServerOutcome,
  type ServerOutcome,
} from "#lib/support/server-outcome.js";

import { tr, type MessageKey } from "#lib/i18n.svelte.js";
import type { HomeChangesRefusal } from "./features";
export interface ParsedApiError {
  status: number;
  code?: string;
  message: string;
  details?: unknown;
  retryable?: boolean;
  /**
   * Structured availability/outcome envelope when the backend supplied one
   * (ENTITLEMENTS-ARCHITECTURE.md §13). Present for denials/blocked/degraded
   * responses; `undefined` for plain errors. Additive — existing fields
   * are unchanged.
   */
  outcome?: ServerOutcome;
  fieldErrors: Record<string, { code: string; message: string }>;
  isValidationError: boolean;
  isAuthError: boolean;
  isForbidden: boolean;
  isNotFound: boolean;
  originalError: unknown;
}

function messageFromUnknown(err: unknown): string {
  if (err instanceof Error && err.message) return err.message;
  if (
    typeof err === "object" &&
    err !== null &&
    "message" in err &&
    typeof (err as { message?: unknown }).message === "string"
  ) {
    return (err as { message: string }).message;
  }
  return tr("ui.errors.anUnknownErrorOccurred");
}

function statusFromUnknown(err: unknown): number {
  if (
    typeof err === "object" &&
    err !== null &&
    "status" in err &&
    typeof (err as { status?: unknown }).status === "number"
  ) {
    return (err as { status: number }).status;
  }
  return 0;
}

export function parseApiError(err: unknown): ParsedApiError {
  const status = statusFromUnknown(err);
  const code =
    typeof err === "object" &&
    err !== null &&
    "code" in err &&
    typeof (err as { code?: unknown }).code === "string"
      ? (err as { code: string }).code
      : undefined;
  const details =
    typeof err === "object" && err !== null && "details" in err
      ? (err as { details?: unknown }).details
      : undefined;
  const retryable =
    typeof err === "object" &&
    err !== null &&
    "retryable" in err &&
    typeof (err as { retryable?: unknown }).retryable === "boolean"
      ? (err as { retryable: boolean }).retryable
      : undefined;
  const outcome = normalizeServerOutcome(details) ?? undefined;
  // The two refusals a person meets for their account, the one while their
  // homelab's address changes and the one after a rollback that kept the saved
  // setup are said in their own language wherever an error is shown.
  const refused = homeChangeRefusalOf({ status, outcome });
  const reason = (details as { reason_code?: unknown } | null | undefined)
    ?.reason_code;
  return {
    status,
    code,
    message: refused
      ? tr(HOME_CHANGE_TEXT[refused])
      : reason === "home_reach_open"
        ? tr("serverHome.reach.open")
        : reason === "rolled_back_setup_undecided"
          ? tr("ui.savedSetup.undecided")
          : status === 409 && reason === "creation_account_changed"
            ? tr("ui.homeAssistantMove.accountUnverified")
            : messageFromUnknown(err),
    details,
    retryable,
    outcome,
    fieldErrors: {},
    isValidationError: status === 400 || status === 422,
    isAuthError: status === 401,
    isForbidden: status === 403,
    isNotFound: status === 404,
    originalError: err,
  };
}

/**
 * What to tell the owner about a refused request: the structured denial's own
 * guidance when the backend sent one, otherwise the error message.
 */
export function denialMessage(parsed: ParsedApiError): string {
  return homeChangeRefusalOf(parsed)
    ? parsed.message
    : parsed.outcome?.userGuidance?.body || parsed.message;
}

/**
 * A refusal because the account has no plan that includes the action
 * (`entitlement_required` / `missing_entitlement`). Its next step is a plan,
 * not a retry.
 */
export function isPlanDenial(
  parsed: Pick<ParsedApiError, "status" | "outcome">,
): boolean {
  const outcome = parsed.outcome;
  return (
    parsed.status === 403 &&
    (outcome?.errorCode === "entitlement_required" ||
      outcome?.reasonCode === "entitlement_required" ||
      outcome?.reasonCode === "missing_entitlement")
  );
}

/** What a person reads about each reason, wherever it surfaces. */
export const HOME_CHANGE_TEXT = {
  plan_required: "maintenance.planNeeded",
  owner_decides: "homeChanges.ownerDecides",
} as const satisfies Record<HomeChangesRefusal, MessageKey>;

/**
 * The one mapping for a page or dialog with failure texts of its own: the plan
 * or owner words of a refused change of a running homelab, null for any other
 * failure.
 */
export function homeChangeRefusalText(error: unknown): string | null {
  const parsed = parseApiError(error);
  return homeChangeRefusalOf(parsed) ? parsed.message : null;
}

/**
 * Why a change of a running homelab was refused: no plan, or the owner decides
 * (a household member). Every other refusal is null.
 */
export function homeChangeRefusalOf(
  parsed: Pick<ParsedApiError, "status" | "outcome">,
): HomeChangesRefusal | null {
  if (isPlanDenial(parsed)) return "plan_required";
  return parsed.status === 403 && parsed.outcome?.reasonCode === "owner_decides"
    ? "owner_decides"
    : null;
}

/** Whether the server or page account guard rejected the request because the signed-in account changed. */
export function isCreationAccountChanged(cause: unknown): boolean {
  const { status, details } = parseApiError(cause);
  return (
    status === 409 &&
    (details as { reason_code?: unknown } | null | undefined)?.reason_code ===
      "creation_account_changed"
  );
}

export function isCancelledRequestError(err: unknown): boolean {
  const maybeAny = err as { name?: unknown; message?: unknown } | null;
  const name = typeof maybeAny?.name === "string" ? maybeAny.name : "";
  const message =
    err instanceof Error
      ? err.message
      : typeof maybeAny?.message === "string"
        ? maybeAny.message
        : "";

  return (
    name === "AbortError" ||
    message.toLowerCase().includes("autocancel") ||
    message.toLowerCase().includes("aborted")
  );
}
