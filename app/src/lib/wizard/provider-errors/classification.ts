import { tr } from "#lib/i18n.svelte.js";

export interface ManagedRuntimeProviderErrorInfo {
  provider?: string;
  providerLabel?: string;
  code?: string;
  category?: string;
  retryHint?: string;
  summary?: string;
  isProviderError: boolean;
}

export const PROVIDER_ERROR_CODE_PATTERN = /\b[A-Z][A-Z0-9]+-\d+(?:-\d+)+\b/;

/**
 * Ordered substring buckets that map a provider error to a category + retry
 * hint. The FIRST bucket whose substrings appear in the combined error text
 * wins, mirroring the original if/else-if order. Encapsulating them as data
 * keeps {@link parseManagedRuntimeProviderError} flat.
 */
interface ProviderErrorCategory {
  category: string;
  retryHint: string;
  any: string[];
}

export const PROVIDER_ERROR_CATEGORIES: ProviderErrorCategory[] = [
  {
    category: "provider_throttle",
    retryHint: "retry_after_provider_cooldown",
    get any() {
      return [
        "vdc-5-1091",
        tr("ui.providerErrors.tooManyRecentCreateAnd"),
        tr("ui.providerErrors.tooManyRecentCreateDelete"),
        "rate limit",
        "rate-limit",
        "ratelimit",
        "throttl",
      ];
    },
  },
  {
    category: "provider_quota",
    retryHint: "free_provider_resources",
    any: [
      "vdc-5-1051",
      "vdc-5-1062",
      "would be exhausted",
      "personal limit",
      "quota exceeded",
      "quota exhausted",
      "insufficient quota",
    ],
  },
  {
    category: "provider_auth",
    retryHint: "contact_provider_support",
    any: [
      "unauthorized",
      "forbidden",
      "invalid credential",
      "invalid api key",
      "authentication failed",
    ],
  },
  {
    category: "provider_conflict",
    retryHint: "contact_provider_support",
    get any() {
      return [
        "service conflict",
        "already exists",
        tr("ui.providerErrors.nameIsAlreadyInUse"),
        "resource conflict",
      ];
    },
  },
];

// classifyProviderError maps the combined error text to a category + retry hint.
// hasProviderSignal carries the provider/code/"simulate enroll" fallback the
// original chain applied when no substring bucket matched.
export function classifyProviderError(
  combined: string,
  hasProviderSignal: boolean,
): { category: string; retryHint: string } {
  for (const rule of PROVIDER_ERROR_CATEGORIES) {
    if (containsAny(combined, rule.any)) {
      return { category: rule.category, retryHint: rule.retryHint };
    }
  }
  if (hasProviderSignal) {
    return { category: "provider_error", retryHint: "" };
  }
  return { category: "", retryHint: "" };
}

// resolveProviderErrorCode returns the first provider-error code found in the
// raw message, falling back to the cleaned summary.
function resolveProviderErrorCode(raw: string, summary: string): string {
  return (
    raw.match(PROVIDER_ERROR_CODE_PATTERN)?.[0] ??
    summary.match(PROVIDER_ERROR_CODE_PATTERN)?.[0] ??
    ""
  );
}

export function parseManagedRuntimeProviderError(
  message: string,
): ManagedRuntimeProviderErrorInfo {
  const raw = message.trim();
  const lower = raw.toLowerCase();
  const summary = stripProviderErrorPrefixes(extractNestedProviderMessage(raw));
  const combined = `${lower}\n${summary.toLowerCase()}`;
  const provider = providerFromError(raw);
  const code = resolveProviderErrorCode(raw, summary);

  const hasProviderSignal = Boolean(
    provider || code || lower.includes("simulate enroll returned"),
  );
  const classified = classifyProviderError(combined, hasProviderSignal);
  const category = classified.category;
  let retryHint = classified.retryHint;
  if (!retryHint && combined.includes("contact support")) {
    retryHint = "contact_provider_support";
  }

  return {
    provider,
    providerLabel: providerLabel(provider),
    code,
    category,
    retryHint,
    summary,
    isProviderError: Boolean(provider || code || category),
  };
}

export function extractNestedProviderMessage(message: string): string {
  const start = message.indexOf("{");
  const end = message.lastIndexOf("}");
  if (start >= 0 && end > start) {
    try {
      const parsed = JSON.parse(message.slice(start, end + 1)) as {
        error?: { message?: unknown };
        message?: unknown;
      };
      const nested =
        typeof parsed.error?.message === "string"
          ? parsed.error.message
          : typeof parsed.message === "string"
            ? parsed.message
            : "";
      if (nested.trim()) return nested.trim();
    } catch {
      // fall through to plain text cleanup
    }
  }
  return message.trim();
}

export function stripProviderErrorPrefixes(message: string): string {
  let out = message.trim();
  let changed = true;
  while (changed) {
    changed = false;
    const before = out;
    out = out
      .replace(/^simulate enroll returned\s+\d+\s*:\s*/i, "")
      .replace(/^create\s+ionos-managed\s+node:\s*/i, "")
      .replace(/^create\s+centron-managed\s+node:\s*/i, "")
      .replace(/^create\s+gcp-managed\s+node:\s*/i, "")
      .replace(/^ionos create server request failed:\s*/i, "")
      .replace(/^centron create server request failed:\s*/i, "")
      .trim();
    changed = out !== before;
  }
  return out;
}

export function providerFromError(message: string): string {
  const lower = message.toLowerCase();
  if (lower.includes("ionos-managed") || lower.includes("ionos")) {
    return "ionos-managed";
  }
  if (lower.includes("centron-managed") || lower.includes("centron")) {
    return "centron-managed";
  }
  if (lower.includes("gcp-managed") || lower.includes("google cloud")) {
    return "gcp-managed";
  }
  return "";
}

export function providerLabel(provider?: string): string {
  switch (provider) {
    case "ionos-managed":
      return "IONOS";
    case "centron-managed":
      return "Centron";
    case "gcp-managed":
      return "Google Cloud";
    default:
      return provider || "";
  }
}

export function containsAny(value: string, needles: string[]): boolean {
  return needles.some((needle) => value.includes(needle));
}
