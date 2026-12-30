import {
  homeChangeRefusalText,
  isCreationAccountChanged,
  parseApiError,
} from "#lib/api/errors.js";
import { isSessionRenewalPending } from "#lib/auth/session-renewal.svelte.js";
import { tr, type MessageKey } from "#lib/i18n.svelte.js";

/** Why the list is not there. An unread list never says that there is none. */
export function existingReadErrorText(cause: unknown): string {
  if (isCreationAccountChanged(cause))
    return tr("ui.homeAssistantMove.accountUnverified");
  if (isSessionRenewalPending(cause)) return tr("sessionRenewal.pending");
  const parsed = parseApiError(cause);
  if (parsed.isForbidden)
    return (
      homeChangeRefusalText(cause) ?? tr("ui.existingHomeAssistant.refused")
    );
  return tr(
    parsed.status === 503
      ? "ui.existingHomeAssistant.unknown"
      : "ui.existingHomeAssistant.loadFailed",
  );
}

/** Why the chosen installation could not be kept or discarded. */
export function existingKeepErrorText(cause: unknown): string {
  if (isCreationAccountChanged(cause))
    return tr("ui.homeAssistantMove.accountUnverified");
  if (isSessionRenewalPending(cause)) return tr("sessionRenewal.pending");
  const parsed = parseApiError(cause);
  if (parsed.isForbidden)
    return (
      homeChangeRefusalText(cause) ?? tr("ui.existingHomeAssistant.refused")
    );
  return tr("ui.existingHomeAssistant.keepFailed");
}

/** Why Home Assistant was not connected by its address. */
export function addressErrorText(cause: unknown): string {
  if (isCreationAccountChanged(cause))
    return tr("ui.homeAssistantMove.accountUnverified");
  if (isSessionRenewalPending(cause)) return tr("sessionRenewal.pending");
  const parsed = parseApiError(cause);
  if (parsed.isForbidden)
    return (
      homeChangeRefusalText(cause) ?? tr("ui.existingHomeAssistant.refused")
    );
  const details = parsed.details as
    { reason_code?: unknown } | null | undefined;
  const reason =
    typeof details?.reason_code === "string" ? details.reason_code : "";
  const byReason: Record<string, MessageKey> = {
    home_assistant_type_conflict:
      "ui.existingHomeAssistant.address.typeConflict",
    home_assistant_link_conflict:
      "ui.existingHomeAssistant.address.linkConflict",
    home_assistant_instance_changed:
      "ui.existingHomeAssistant.address.instanceChanged",
    home_assistant_identity_unproven:
      "ui.existingHomeAssistant.address.identityUnproven",
    home_assistant_version_unsupported:
      "ui.existingHomeAssistant.address.versionUnsupported",
  };
  const key =
    byReason[reason] ??
    (parsed.code === "home_assistant_probe_failed"
      ? "ui.existingHomeAssistant.address.notReached"
      : parsed.code === "lan_executor_unavailable"
        ? "ui.existingHomeAssistant.address.hosted"
        : reason && parsed.status !== 503
          ? "ui.existingHomeAssistant.address.tokenRefused"
          : parsed.status === 400
            ? "ui.existingHomeAssistant.address.invalid"
            : "ui.existingHomeAssistant.address.failed");
  return tr(key);
}
