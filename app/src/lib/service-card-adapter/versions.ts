import type {
  ServiceStatusKind,
  ServiceUpdate,
} from "@kombiverselabs/ui/service";
import type {
  ApplicationRecommendation,
  ServiceVersionInfo,
} from "#lib/api/services.js";
import { formatDate, tr, type MessageKey } from "#lib/i18n.svelte.js";

/** The installed version chip, only when a real measurement exists. */
export function serviceCardVersion(
  version?: ServiceVersionInfo | null,
): string | undefined {
  return version?.current?.trim() || undefined;
}

/** The version an application is being updated to right now. */
export function updatingTo(
  version?: ServiceVersionInfo | null,
): string | undefined {
  return version?.update_state === "updating"
    ? version.updating_to?.trim() || version.latest?.trim() || undefined
    : undefined;
}

/** An app restarts while it is updated; that is no fault of it. */
export function faultFromUpdate(
  status: ServiceStatusKind,
  version?: ServiceVersionInfo | null,
): boolean {
  return status === "error" && Boolean(updatingTo(version));
}

/** An update nobody has to start: it runs, or Homelab installs it by itself. */
export function updatesItself(version?: ServiceVersionInfo | null): boolean {
  return Boolean(updatingTo(version)) || version?.update_state === "automatic";
}

/**
 * The update strip, with `message` as its whole line. It exists only for a
 * running update or a measured one: the backend said one is available AND a
 * latest version is known. An unknown latest never produces an invented target.
 */
export function serviceCardUpdate(
  version?: ServiceVersionInfo | null,
): ServiceUpdate | undefined {
  const from = version?.current?.trim() || tr("ui.serviceCards.versionUnknown");
  const running = updatingTo(version);
  if (running) {
    return {
      from,
      to: running,
      message: tr("ui.serviceCards.update.updating", { to: running }),
    };
  }
  const to = version?.latest?.trim();
  if (!version?.update_available || !to) return undefined;
  const note = serviceCardUpdateNote(version);
  return {
    from,
    to,
    message: note
      ? tr("ui.serviceCards.update.strip", { to, note })
      : tr("ui.serviceCards.update.stripPlain", { from, to }),
  };
}

/**
 * The short qualifier of an update on the card strip, so "1.119.1 available ·
 * recommended" fits a phone card: a security fix first, then that Homelab
 * installs it by itself, then a version arriving with a StackKits release, then
 * kombify's recommendation.
 */
function serviceCardUpdateNote(
  version: ServiceVersionInfo,
): string | undefined {
  const automatic = version.update_state === "automatic";
  if (version.security_fix) {
    return automatic
      ? tr("ui.serviceCards.update.short.securityAutomatic")
      : tr("ui.serviceCards.update.short.security");
  }
  if (automatic) return tr("ui.serviceCards.update.short.automatic");
  if (version.update_mode === "bundled") {
    return tr("ui.serviceCards.update.short.bundled");
  }
  if (
    version.update_mode === "application_update" ||
    version.update_mode === "database_upgrade"
  ) {
    return version.recommendation?.verdict === "recommended"
      ? tr("ui.serviceCards.update.short.recommended")
      : tr("ui.serviceCards.update.short.wait");
  }
  return undefined;
}

/** The strip tone: a security fix is not an ordinary update. */
function serviceCardUpdateTone(
  version?: ServiceVersionInfo | null,
): "security" | undefined {
  return version?.update_available && version.security_fix
    ? "security"
    : undefined;
}

/** Card class carrying the strip tone (see app.css `.kf-update-security`). */
export function serviceCardUpdateClass(
  version?: ServiceVersionInfo | null,
): string | undefined {
  return serviceCardUpdateTone(version) ? "kf-update-security" : undefined;
}

const RECOMMENDATION_KEYS: Record<string, MessageKey> = {
  checked: "ui.serviceCards.recommend.checked",
  security_fix: "ui.serviceCards.recommend.securityFix",
  settled: "ui.serviceCards.recommend.settled",
  too_new: "ui.serviceCards.recommend.tooNew",
  age_unknown: "ui.serviceCards.recommend.ageUnknown",
  major: "ui.serviceCards.recommend.major",
  pre_release: "ui.serviceCards.recommend.preRelease",
  vulnerable: "ui.serviceCards.recommend.vulnerable",
  end_of_support: "ui.serviceCards.recommend.endOfSupport",
};

const LATEST_UNKNOWN_KEYS: Record<string, MessageKey> = {
  floating_tag: "ui.serviceDetail.version.latestNoNumber",
  unparsed_tag: "ui.serviceDetail.version.latestNoNumber",
  digest_pinned: "ui.serviceDetail.version.latestNoNumber",
  no_comparable_tags: "ui.serviceDetail.version.latestNoNumber",
  installed_version_unknown: "ui.serviceDetail.version.latestNoNumber",
  update_check_disabled: "ui.serviceDetail.version.latestNotSearched",
  feed_disabled: "ui.serviceDetail.version.latestNotSearched",
  registry_unreachable: "ui.serviceDetail.version.latestUnread",
  registry_denied: "ui.serviceDetail.version.latestUnread",
  registry_unsupported: "ui.serviceDetail.version.latestUnread",
  feed_unreachable: "ui.serviceDetail.version.latestUnread",
  feed_invalid: "ui.serviceDetail.version.latestUnread",
  feed_stale: "ui.serviceDetail.version.latestUnread",
  receipt_mismatch: "ui.serviceDetail.version.latestUnread",
  advisory_feed_unverified: "ui.serviceDetail.version.latestUnread",
  upstream_unverified: "ui.serviceDetail.version.latestUnread",
};

/** Why no newer version can be named, in one sentence. */
export function latestVersionUnknownText(reasonCode?: string): string {
  return tr(
    LATEST_UNKNOWN_KEYS[reasonCode ?? ""] ??
      "ui.serviceDetail.version.latestUnknown",
  );
}

/** Why a newer version is not offered: the home's own software comes first. */
export function homeUpdateFirstText(
  version?: ServiceVersionInfo | null,
): string | undefined {
  return version?.reason_code === "stackkits_release_too_old"
    ? tr("ui.serviceDetail.version.homeUpdateFirst")
    : undefined;
}

const UPDATE_PATH_KEYS: Record<string, MessageKey> = {
  stackkit_upgrade: "ui.serviceCards.update.withStackKitsRelease",
  bundled: "ui.serviceCards.update.withStackKitsRelease",
  application_update: "ui.serviceDetail.version.pathThisApp",
  own_application: "ui.serviceDetail.version.pathThisApp",
  database_upgrade: "ui.serviceDetail.version.pathThisApp",
  adopt_required: "ui.serviceDetail.version.pathAfterAdding",
  unavailable: "ui.serviceDetail.version.pathNone",
};

/** How an update of this application arrives. */
export function updatePathText(mode: string): string {
  return tr(UPDATE_PATH_KEYS[mode] ?? "ui.serviceDetail.version.valueUnknown");
}

const VERSION_SOURCE_KEYS: Record<string, MessageKey> = {
  image_tag: "ui.serviceDetail.version.sourceApp",
  image_label: "ui.serviceDetail.version.sourceApp",
  image_digest: "ui.serviceDetail.version.sourceKombify",
};

/** Where the installed version was read. */
export function versionSourceText(source: string): string {
  return source === "stackkit"
    ? "StackKits"
    : tr(
        VERSION_SOURCE_KEYS[source] ?? "ui.serviceDetail.version.valueUnknown",
      );
}

/** kombify's opinion on a version with its reason, in one line. */
export function recommendationText(
  recommendation?: ApplicationRecommendation,
): string | undefined {
  const key = recommendation && RECOMMENDATION_KEYS[recommendation.reason];
  if (!key) return undefined;
  const date = (value?: string) => (value ? formatDate(value) : "");
  return tr(key, {
    since: date(recommendation.available_since),
    settled: date(recommendation.settled_at),
  });
}

/**
 * The full explanation of an application update for the detail page: that it
 * runs, or a security fix with its highest severity, and that Homelab installs
 * it by itself, kombify's recommendation with its reason, or that it arrives
 * with a StackKits release.
 */
export function serviceCardUpdateDetail(
  version: ServiceVersionInfo,
): string | undefined {
  const running = updatingTo(version);
  if (running) return tr("ui.serviceCards.update.updating", { to: running });
  const parts: string[] = [];
  if (version.security_fix) {
    const severity = highestAdvisorySeverity(version.advisories);
    parts.push(
      severity
        ? tr("ui.serviceCards.update.securityFixSeverity", {
            severity: advisorySeverityLabel(severity),
          })
        : tr("ui.serviceCards.update.securityFix"),
    );
  }
  if (version.update_state === "automatic") {
    parts.push(tr("ui.serviceCards.update.short.automatic"));
  } else if (version.update_mode === "bundled") {
    parts.push(tr("ui.serviceCards.update.withStackKitsRelease"));
  } else if (
    version.update_mode === "application_update" ||
    version.update_mode === "database_upgrade"
  ) {
    const opinion = version.security_fix
      ? undefined
      : recommendationText(version.recommendation);
    if (opinion) parts.push(opinion);
  }
  return parts.length ? parts.join(" · ") : undefined;
}

/**
 * The card's neutral note beside the update strip: an advisory without an
 * offered fix, or facts that are not verified.
 */
export function serviceCardVersionNotice(
  version?: ServiceVersionInfo | null,
): string | undefined {
  if (!version || (version.update_available && version.security_fix)) {
    return undefined;
  }
  const affecting = version.advisories?.filter(
    (advisory) => advisory.affects === "installed",
  );
  const severity = highestAdvisorySeverity(affecting);
  if (severity) {
    return tr("ui.serviceCards.update.advisory", {
      severity: advisorySeverityLabel(severity),
    });
  }
  if (version.evidence_status === "not_verified") {
    return tr("ui.serviceCards.update.notVerified");
  }
  return undefined;
}

const SEVERITY_ORDER = ["critical", "high", "medium", "low", "unknown"];

function highestAdvisorySeverity(
  advisories?: ServiceVersionInfo["advisories"],
): string | undefined {
  if (!advisories?.length) return undefined;
  const rank = (severity: string) => {
    const index = SEVERITY_ORDER.indexOf(severity);
    return index < 0 ? SEVERITY_ORDER.length : index;
  };
  return advisories
    .map((advisory) => advisory.severity)
    .sort((a, b) => rank(a) - rank(b))[0];
}

const SEVERITY_KEYS: Record<string, MessageKey> = {
  critical: "ui.serviceCards.severity.critical",
  high: "ui.serviceCards.severity.high",
  medium: "ui.serviceCards.severity.medium",
  low: "ui.serviceCards.severity.low",
  unknown: "ui.serviceCards.severity.unknown",
};

export function advisorySeverityLabel(severity: string): string {
  return tr(SEVERITY_KEYS[severity] ?? "ui.serviceCards.severity.unknown");
}
