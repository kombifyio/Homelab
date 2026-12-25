/**
 * Localized text for Wallet refusals and item facts, resolved at render time.
 * A refusal maps by its reason code; a reason without a localized message
 * shows the Gateway's own guidance, and nothing at all falls back to a generic
 * message. Message IDs live in `messages/*.json`.
 */
import { tr, type MessageKey } from "#lib/i18n.svelte.js";
import { WalletApiError } from "./wallet-api.js";
import { SESSION_RENEWAL_PENDING_CODE } from "#lib/auth/session-renewal.svelte.js";
import { WalletTransportClientError } from "./transport.js";
import { readsServerText } from "#lib/support/server-text.js";

const REASONS: Record<string, MessageKey> = {
  [SESSION_RENEWAL_PENDING_CODE]: "kwallet.denied.auth_required",
  owner_unknown: "kwallet.denied.owner_unknown",
  wallet_owner_required: "kwallet.denied.owner_required",
  item_unknown: "kwallet.denied.item_unknown",
  item_denied: "kwallet.denied.item_denied",
  lease_replayed: "kwallet.denied.replayed",
  capture_invalid: "kwallet.denied.capture_invalid",
  item_conflict: "kwallet.denied.conflict",
  name_conflict: "kwallet.denied.name_conflict",
  version_conflict: "kwallet.denied.conflict",
  generation_conflict: "kwallet.denied.conflict",
  generation_pin_conflict: "kwallet.denied.conflict",
  body_too_large: "kwallet.denied.too_large",
  custody_partition_shredded: "kwallet.denied.shredded",
  network_unavailable: "kwallet.denied.unavailable",
  value_use_only: "kwallet.denied.value_use_only",
  wallet_item_not_owned: "kwallet.denied.item_not_owned",
  wallet_item_not_active: "kwallet.denied.item_not_active",
  sign_policy_invalid: "kwallet.denied.sign_policy_invalid",
  sign_policy_missing: "kwallet.denied.sign_policy_missing",
  ssh_ca_invalid: "kwallet.denied.ssh_ca_invalid",
  item_action_unsupported: "kwallet.denied.item_action_unsupported",
};

const TRANSPORT: Record<string, MessageKey> = {
  capture_key_invalid: "kwallet.denied.capture_key_untrusted",
  capture_key_untrusted: "kwallet.denied.capture_key_untrusted",
  owner_subject_invalid: "kwallet.denied.owner_unknown",
  value_too_large: "kwallet.error.value_too_large",
};

export function walletErrorMessage(error: unknown): string {
  if (error instanceof WalletTransportClientError)
    return tr(TRANSPORT[error.code] ?? "kwallet.denied.transport");
  if (error instanceof WalletApiError) {
    const known = REASONS[error.reason];
    if (known) return tr(known);
    if (error.retryable) return tr("kwallet.denied.unavailable");
    // The Gateway writes its guidance in English.
    return (
      (readsServerText() ? error.guidance : null) ??
      tr("kwallet.denied.generic")
    );
  }
  return tr("kwallet.denied.transport");
}

const TYPES: Record<string, MessageKey> = {
  generic_secret: "kwallet.type.generic_secret",
  login: "kwallet.type.login",
  variable: "kwallet.type.variable",
  configuration: "kwallet.type.configuration",
  node_access_profile: "kwallet.type.node_access_profile",
  parent_credential: "kwallet.type.parent_credential",
  ssh_ca: "kwallet.type.ssh_ca",
  ai_credential: "kwallet.type.ai_credential",
};

export function itemTypeLabel(itemType: string): string {
  return tr(TYPES[itemType] ?? "kwallet.type.other");
}
