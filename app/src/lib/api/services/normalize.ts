import { isAppLogoUrl } from "../../brand-logo";
import type {
  ApplicationAdvisory,
  ApplicationLink,
  ApplicationRecommendation,
  ApplicationVersionOffer,
  DatabaseVersionFact,
  ServiceCatalogEvidence,
  ServiceCatalogLogo,
  ServiceCatalogLogoSource,
  ServiceCatalogRef,
  ServiceClient,
  ServicePlacementClass,
  ServiceSupport,
  ServiceVendor,
  ServiceVersionInfo,
} from "./types";

export function requireKitDeploymentId(
  kitDeploymentId: string | undefined,
  context: string,
): string {
  const value = kitDeploymentId?.trim();
  if (!value) throw new Error(`${context}: missing kit deployment identity`);
  return value;
}

const PLACEMENT_CLASSES: readonly ServicePlacementClass[] = [
  "local",
  "cloud",
  "managed",
  "unknown",
];

/** A recognised placement class, or undefined so callers fall back to heuristics. */
export function parsePlacementClass(
  value: unknown,
): ServicePlacementClass | undefined {
  if (typeof value !== "string") return undefined;
  const normalized = value.trim().toLowerCase();
  // `serverless` is a deprecated alias of managed on the Brand side.
  if (normalized === "serverless") return "managed";
  return PLACEMENT_CLASSES.find((candidate) => candidate === normalized);
}

function textField(
  record: Record<string, unknown>,
  key: string,
): string | undefined {
  const value = record[key];
  return typeof value === "string" && value.trim() ? value.trim() : undefined;
}

export function normalizeCatalogRef(
  value: unknown,
): ServiceCatalogRef | undefined {
  if (!value || typeof value !== "object") return undefined;
  const record = value as Record<string, unknown>;
  const id = textField(record, "id");
  if (!id) return undefined;
  return {
    id,
    display_name: textField(record, "display_name"),
    category: textField(record, "category"),
    brand_domain: textField(record, "brand_domain"),
    web_port:
      typeof record.web_port === "number" && record.web_port > 0
        ? record.web_port
        : undefined,
    guide_url: httpsUrl(record.guide_url),
    vendor: normalizeVendor(record.vendor),
    clients: normalizeClients(record.clients),
    homepage_url: httpsUrl(record.homepage_url),
    evidence: normalizeEvidence(record.evidence),
    logo: normalizeLogo(record.logo),
    logo_removed: record.logo_removed === true || undefined,
    summary: textField(record, "summary"),
    links: normalizeLinks(record.links),
  };
}

const LINK_KINDS = ["guide", "client", "source", "support"];

function normalizeLinks(value: unknown): ApplicationLink[] | undefined {
  if (!Array.isArray(value)) return undefined;
  const links = value.flatMap((entry) => {
    const item = (entry ?? {}) as Record<string, unknown>;
    const url = httpsUrl(item.url);
    const label = textField(item, "label");
    const platform = String(item.platform);
    if (!url || !label || !LINK_KINDS.includes(String(item.kind))) return [];
    if (item.kind !== "client")
      return [{ kind: item.kind, label, url } as ApplicationLink];
    if (platform !== "web" && !CLIENT_PLATFORMS.includes(platform)) return [];
    return [{ kind: item.kind, platform, label, url } as ApplicationLink];
  });
  return links.length ? links : undefined;
}

const CATALOG_EVIDENCE: readonly ServiceCatalogEvidence[] = [
  "label",
  "image",
  "name",
  "http_fingerprint",
  "released_catalog",
];

function normalizeEvidence(value: unknown): ServiceCatalogEvidence | undefined {
  return CATALOG_EVIDENCE.find((evidence) => evidence === value);
}

const LOGO_SOURCES: readonly ServiceCatalogLogoSource[] = [
  "dashboard-icons",
  "simple-icons",
  "kombify",
];

/**
 * A logo is only ever drawn from kombify or from the application itself: a URL
 * that points anywhere else is dropped, so the monogram shows instead of a
 * hot-linked third-party image.
 */
function normalizeLogo(value: unknown): ServiceCatalogLogo | undefined {
  if (!value || typeof value !== "object") return undefined;
  const record = value as Record<string, unknown>;
  const url = appIconUrlField(record.url);
  const source = LOGO_SOURCES.find((candidate) => candidate === record.source);
  if (!url || !source) return undefined;
  return {
    url,
    light_url: appIconUrlField(record.light_url),
    dark_url: appIconUrlField(record.dark_url),
    source,
  };
}

function appIconUrlField(value: unknown): string | undefined {
  return typeof value === "string" && isAppLogoUrl(value) ? value : undefined;
}

function httpsUrl(value: unknown): string | undefined {
  return typeof value === "string" && value.startsWith("https://")
    ? value
    : undefined;
}

function normalizeVendor(value: unknown): ServiceVendor | undefined {
  if (!value || typeof value !== "object") return undefined;
  const record = value as Record<string, unknown>;
  const support = Array.isArray(record.support)
    ? record.support.flatMap((entry) => {
        const item = (entry ?? {}) as Record<string, unknown>;
        const url = httpsUrl(item.url);
        const kind = item.kind;
        return url &&
          (kind === "donate" || kind === "sponsor" || kind === "purchase")
          ? [{ kind, url } as ServiceSupport]
          : [];
      })
    : undefined;
  const vendor: ServiceVendor = {
    name: textField(record, "name"),
    website: httpsUrl(record.website),
    docs: httpsUrl(record.docs),
    license: textField(record, "license"),
    support: support?.length ? support : undefined,
  };
  return Object.values(vendor).some(Boolean) ? vendor : undefined;
}

const CLIENT_PLATFORMS = ["android", "ios", "windows", "macos", "linux"];

function normalizeClients(value: unknown): ServiceClient[] | undefined {
  if (!Array.isArray(value)) return undefined;
  const clients = value.flatMap((entry) => {
    const item = (entry ?? {}) as Record<string, unknown>;
    const url = httpsUrl(item.url);
    if (
      !url ||
      !CLIENT_PLATFORMS.includes(String(item.platform)) ||
      (item.kind !== "store" && item.kind !== "download")
    )
      return [];
    return [{ platform: item.platform, kind: item.kind, url } as ServiceClient];
  });
  return clients.length ? clients : undefined;
}

export function normalizeVersionInfo(
  value: unknown,
): ServiceVersionInfo | undefined {
  if (!value || typeof value !== "object") return undefined;
  const record = value as Record<string, unknown>;
  const version: ServiceVersionInfo = {
    current: textField(record, "current"),
    source: textField(record, "source"),
    image: textField(record, "image"),
    latest: textField(record, "latest"),
    latest_tag: textField(record, "latest_tag"),
    update_available: record.update_available === true,
    checked_at: textField(record, "checked_at"),
    update_mode: textField(record, "update_mode"),
    reason_code: textField(record, "reason_code"),
    evidence_status: textField(record, "evidence_status"),
    evidence_reason_code: textField(record, "evidence_reason_code"),
    observed_at: textField(record, "observed_at"),
    update_setting: textField(record, "update_setting"),
    update_state: textField(record, "update_state"),
    updating_to: textField(record, "updating_to"),
    latest_digest: textField(record, "latest_digest"),
    tested: typeof record.tested === "boolean" ? record.tested : undefined,
    release_notes_url: httpsField(record, "release_notes_url"),
    recommendation: recommendationOf(record.recommendation),
    newer_versions: offerList(record.newer_versions),
    advisories: advisoryList(record.advisories),
    security_fix: securityFix(record.security_fix),
    database: databaseFact(record.database),
  };
  // A version block with nothing measured carries no information.
  return version.current ||
    version.latest ||
    version.image ||
    version.reason_code ||
    version.evidence_status ||
    version.database
    ? version
    : undefined;
}

function databaseFact(value: unknown): DatabaseVersionFact | undefined {
  if (!value || typeof value !== "object") return undefined;
  const record = value as Record<string, unknown>;
  const name = textField(record, "name");
  const current = textField(record, "current");
  if (!name || !current) return undefined;
  return {
    name,
    product: textField(record, "product"),
    guided_move: record.guided_move === true,
    current,
    supported_until: textField(record, "supported_until"),
    newer_versions: offerList(record.newer_versions),
  };
}

function httpsField(
  record: Record<string, unknown>,
  key: string,
): string | undefined {
  const value = textField(record, key);
  return value?.startsWith("https://") ? value : undefined;
}

function offerOf(value: unknown): ApplicationVersionOffer | undefined {
  if (!value || typeof value !== "object") return undefined;
  const record = value as Record<string, unknown>;
  const version = textField(record, "version");
  if (!version) return undefined;
  return {
    version,
    digest: textField(record, "digest"),
    tested: record.tested === true,
    release_notes_url: httpsField(record, "release_notes_url"),
    published_at: textField(record, "published_at"),
    recommendation: recommendationOf(record.recommendation),
  };
}

function recommendationOf(
  value: unknown,
): ApplicationRecommendation | undefined {
  if (!value || typeof value !== "object") return undefined;
  const record = value as Record<string, unknown>;
  const verdict = textField(record, "verdict");
  const reason = textField(record, "reason");
  const step = textField(record, "step");
  if (!verdict || !reason || !step) return undefined;
  return {
    verdict,
    reason,
    step,
    available_since: textField(record, "available_since"),
    settled_at: textField(record, "settled_at"),
  };
}

function offerList(value: unknown): ApplicationVersionOffer[] | undefined {
  if (!Array.isArray(value)) return undefined;
  const offers = value.flatMap((item) => offerOf(item) ?? []);
  return offers.length ? offers : undefined;
}

function securityFix(
  value: unknown,
): (ApplicationVersionOffer & { advisories: string[] }) | undefined {
  const offer = offerOf(value);
  if (!offer) return undefined;
  const ids = (value as Record<string, unknown>).advisories;
  return {
    ...offer,
    advisories: Array.isArray(ids)
      ? ids.filter((id): id is string => typeof id === "string")
      : [],
  };
}

function advisoryList(value: unknown): ApplicationAdvisory[] | undefined {
  if (!Array.isArray(value)) return undefined;
  const advisories = value.flatMap((item): ApplicationAdvisory[] => {
    if (!item || typeof item !== "object") return [];
    const record = item as Record<string, unknown>;
    const id = textField(record, "id");
    const url = httpsField(record, "url");
    if (!id) return [];
    return [
      {
        id,
        severity: textField(record, "severity") ?? "unknown",
        cvss: typeof record.cvss === "number" ? record.cvss : undefined,
        fixed_version: textField(record, "fixed_version"),
        url: url ?? "",
        affects: textField(record, "affects") ?? "unknown",
        high: record.high === true,
      },
    ];
  });
  return advisories.length ? advisories : undefined;
}

export function stringList(value: unknown): string[] {
  return Array.isArray(value)
    ? value.filter((entry): entry is string => typeof entry === "string")
    : [];
}
