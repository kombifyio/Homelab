/**
 * kombify-Homelab Provider Error Classification
 *
 * Parsing, classification, and user-facing detail rendering for Unifier and
 * managed-runtime/cloud-provider errors. Split out of tasks.ts so the error
 * domain language lives in one focused module that task-updates.ts consumes.
 */
import { tr } from "#lib/i18n.svelte.js";
import { parseManagedRuntimeProviderError } from "./provider-errors/classification.js";
import {
  ERROR_TROUBLESHOOTING,
  type TroubleshootingEntry,
} from "./provider-errors/guide.js";
import {
  TROUBLESHOOTING_RULES,
  troubleshootingRuleMatches,
} from "./provider-errors/rules.js";

export {
  PROVIDER_ERROR_CATEGORIES,
  PROVIDER_ERROR_CODE_PATTERN,
  classifyProviderError,
  containsAny,
  extractNestedProviderMessage,
  parseManagedRuntimeProviderError,
  providerFromError,
  providerLabel,
  stripProviderErrorPrefixes,
  type ManagedRuntimeProviderErrorInfo,
} from "./provider-errors/classification.js";
export { ERROR_TROUBLESHOOTING } from "./provider-errors/guide.js";
export {
  TROUBLESHOOTING_RULES,
  isBackupCopyNotFinished,
  isProviderDeletionPending,
} from "./provider-errors/rules.js";

// retryHintGuidance maps a parsed retry hint to the English "next step" line that
// is appended to the provider-error details block.
function retryHintGuidance(retryHint?: string): string {
  switch (retryHint) {
    case "retry_after_provider_cooldown":
      return tr("ui.providerErrors.nextStepWaitForThe");
    case "free_provider_resources":
      return tr("ui.providerErrors.nextStepCheckLimitsQuota");
    case "contact_provider_support":
      return tr("ui.providerErrors.nextStepCheckTheProvider");
    default:
      return tr("ui.providerErrors.nextStepCheckTheLifecycle");
  }
}

export function buildManagedRuntimeProviderErrorDetails(
  errorMessage: string,
  backendDetails?: string,
): string {
  const info = parseManagedRuntimeProviderError(
    `${errorMessage}
${backendDetails ?? ""}`,
  );
  if (!info.isProviderError) return "";

  const lines = [tr("ui.providerErrors.theCloudProviderRejectedServer")];
  if (info.providerLabel)
    lines.push(
      tr("ui.providerErrors.provider", { provider: info.providerLabel }),
    );
  if (info.code)
    lines.push(tr("ui.providerErrors.errorCode", { code: info.code }));
  if (info.summary)
    lines.push(
      tr("ui.providerErrors.providerMessage", { summary: info.summary }),
    );

  lines.push(retryHintGuidance(info.retryHint));

  lines.push("");
  lines.push(tr("ui.providerErrors.technicalDetails"));
  lines.push(errorMessage);
  return lines.join("\n");
}

/**
 * Reports whether an error line exposes internal field paths or machine error
 * codes (for example `invalid_stackspec`, `access.cloud-public-admin.exposure`,
 * `install.platform.*`) that belong inside collapsed technical details rather
 * than primary owner-facing copy.
 */
const TECHNICAL_FAILURE_PATTERNS: readonly RegExp[] = [
  /\b(?:invalid_stackspec|privileged_route_[a-z_]+|contract_conflict|unrealized_capability|stackkit_[a-z_]+|typed_stackkit_[a-z_]+|remote_ssh_[a-z_]+|opentofu_[a-z_]+|backup_[a-z_]+|refused_fields|migration_blockers)\b/i,
  /\b(?:access\.[a-z0-9_-]+\.[a-z0-9_-]+|install\.platform\.[a-z0-9._-]+|install\.bootstrapLevel\b|(?:spec|resolvedPlan|stackkit_outputs)\.[a-z0-9_-]+(?:\.[a-z0-9_-]+)*)/i,
  /\bstackkit\/v\d/i,
  /\bstack-spec\.ya?ml\b/i,
  /\bspecv2:/i,
  /\b(?:error_code|reason_code)\s*[:=]/i,
  /\b[a-z]{3,}_[a-z]{3,}(?:_[a-z0-9]+)+\b/,
];

export function looksLikeTechnicalFailureText(text?: string): boolean {
  const trimmed = text?.trim();
  if (!trimmed) return false;
  return TECHNICAL_FAILURE_PATTERNS.some((pattern) => pattern.test(trimmed));
}

/**
 * Map error messages to troubleshooting categories
 */
export function getTroubleshootingForError(
  error: string,
): TroubleshootingEntry {
  const lowerError = error.toLowerCase();
  for (const rule of TROUBLESHOOTING_RULES) {
    if (troubleshootingRuleMatches(rule, error, lowerError)) {
      return ERROR_TROUBLESHOOTING[rule.entry];
    }
  }
  return ERROR_TROUBLESHOOTING.unknown_error;
}
