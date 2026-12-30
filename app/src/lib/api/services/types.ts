export type ManagedServiceAction =
  | "start"
  | "stop"
  | "restart"
  | "logs"
  | "freeze"
  | "unfreeze"
  | "update"
  /** Keep the update: the data retained from before it is removed. */
  | "accept_update"
  /** Return to the release and data from before the update. */
  | "rollback_update"
  | "backup";

/**
 * Guardrail actions are applied synchronously by the control plane: no job is
 * enqueued and no agent is contacted, so they carry no inventory revision and
 * their response has no job id.
 */
export const SERVICE_LOCK_ACTIONS: ReadonlySet<ManagedServiceAction> = new Set([
  "freeze",
  "unfreeze",
]);

/**
 * Canonical service read model (`GET /api/v1/services`,
 * `GET /api/v1/services/{id}`), served from the persisted service aggregate
 * (migration 073/074, `ApplyServiceEvent`).
 */
export interface CanonicalServiceHealth {
  state: string;
  observed_at?: string;
  reason_code?: string;
  /**
   * Why kombify does not repair an unhealthy service any further: the repair
   * was never allowed, or every attempt was used up.
   */
  repair_refusal?: "permission" | "failed" | string;
}

/** One separately measured cause; several can apply at the same time. */
export interface AdoptedIncidentCause {
  class:
    | "service_failure"
    | "host_failure"
    | "permission_missing"
    | "unclear_reply"
    | string;
  reason_code: string;
}

export interface AdoptedIncidentEpisode {
  episode_id: string;
  opened_at?: string;
  resolved_at?: string;
  cause_class?: string;
  restart_attempted: boolean;
  functional_check_status?: string;
}

/**
 * The problem case of exactly one adopted Home Assistant installation. Only
 * the read of one service or application carries it, for the server's owner.
 */
export interface AdoptedIncident {
  state:
    | "none"
    | "open"
    | "awaiting_functional_check"
    | "awaiting_readback"
    | "earlier_open"
    | "resolved"
    | "unconfirmed"
    | "unavailable"
    | string;
  episode_id?: string;
  /** Recorded for another container, source revision or adoption. */
  earlier_installation?: boolean;
  opened_at?: string;
  /** Only with a passed functional check. */
  resolved_at?: string;
  functional_check_status?: string;
  functional_checked_at?: string;
  /** Why the last functional check left the case open. */
  check_reason_code?: string;
  causes: AdoptedIncidentCause[];
  next_step?:
    | "restart"
    | "review_consent"
    | "reconnect_server"
    | "check_again"
    | "await_escalation"
    | "repair_prepared"
    | "name_expected_effect"
    | "trigger_expected_effect"
    | string;
  action_card_id?: string;
  escalation?: "pending" | "sent" | string;
  recurrence_count: number;
  history?: AdoptedIncidentEpisode[];
}

export interface CanonicalPlacementFreshness {
  state: "recorded" | "unknown" | string;
  age_seconds?: number;
}

export interface CanonicalServicePlacement {
  provider_id?: string;
  managed_target_ref?: string;
  provider_receipt_ref?: string;
  sla_policy_ref?: string;
  backup_policy_ref?: string;
  evidence_ref?: string;
  observed_at?: string;
  freshness: CanonicalPlacementFreshness;
}

export interface CanonicalServiceMutationLock {
  state: "unlocked" | "locked" | string;
  reason_code?: string;
  actor?: string;
  changed_at?: string;
}

/** Catalog recognition of a service or application (additive backend field). */
export interface ServiceCatalogRef {
  id: string;
  display_name?: string;
  category?: string;
  /** Vendor domain used for the logo lookup. */
  brand_domain?: string;
  /** Default UI port inside the container. */
  web_port?: number;
  /** Our guide or article for this application, when one exists. */
  guide_url?: string;
  /** The upstream project, from the StackKits catalog (additive backend field). */
  vendor?: ServiceVendor;
  /** Official end-user clients (stores and installers), when the catalog lists any. */
  clients?: ServiceClient[];
  /** The project website of the recognized application (https only). */
  homepage_url?: string;
  /**
   * `allowed` when the pinned StackKits catalog lets kombify.io dashboards
   * frame the application; absent means blocked.
   */
  embed?: "allowed" | "blocked";
  /** How the application was recognized, strongest evidence first. */
  evidence?: ServiceCatalogEvidence;
  /**
   * The application's logo on our own asset host. Absent means no logo is
   * known (or it was removed): draw a monogram, never a third-party image.
   */
  logo?: ServiceCatalogLogo;
  /** The catalog removed this application's logo: draw the monogram. */
  logo_removed?: boolean;
  /** What an own application is for, in the words of the person who set it. */
  summary?: string;
  /** The links a person gave an own application; they replace the catalog's. */
  links?: ApplicationLink[];
}

export type ApplicationLinkKind = "guide" | "client" | "source" | "support";

/** One link of an own application's profile; https only. */
export interface ApplicationLink {
  kind: ApplicationLinkKind;
  /** Where the client runs; only a client link has one. */
  platform?: ServiceClient["platform"] | "web";
  label: string;
  url: string;
}

/** The layer that recognized an application (container labels beat image names). */
export type ServiceCatalogEvidence =
  | "label"
  | "image"
  | "name"
  | "http_fingerprint"
  | "released_catalog";

/** Where a mirrored logo comes from; every source is mirrored on our asset host. */
export type ServiceCatalogLogoSource =
  | "dashboard-icons"
  | "simple-icons"
  | "kombify";

export interface ServiceCatalogLogo {
  /** The logo, an SVG when mirrored, otherwise a PNG. */
  url: string;
  /** Variant for a light UI theme, when the icon set ships one. */
  light_url?: string;
  /** Variant for a dark UI theme, when the icon set ships one. */
  dark_url?: string;
  source: ServiceCatalogLogoSource;
}

export interface ServiceSupport {
  kind: "donate" | "sponsor" | "purchase";
  url: string;
}

export interface ServiceVendor {
  name?: string;
  website?: string;
  docs?: string;
  license?: string;
  support?: ServiceSupport[];
}

export interface ServiceClient {
  platform: "android" | "ios" | "windows" | "macos" | "linux";
  kind: "store" | "download";
  url: string;
}

/**
 * Measured version facts (additive backend field). `current` and `latest`
 * are never invented: `latest` exists only after a real registry or release
 * check succeeded, otherwise `reason_code` says why it is unknown.
 */
export interface ServiceVersionInfo {
  current?: string;
  source?: "image_tag" | "image_label" | "stackkit" | "image_digest" | string;
  image?: string;
  latest?: string;
  /** The published tag of `latest`, exactly as an update of the image names it. */
  latest_tag?: string;
  update_available?: boolean;
  checked_at?: string;
  update_mode?:
    | "stackkit_upgrade"
    | "adopt_required"
    | "unavailable"
    | "application_update"
    | "bundled"
    | "database_upgrade"
    | "own_application"
    | string;
  reason_code?: string;
  /**
   * Application release facts of a StackKits-managed application from the
   * verified StackKits application release feed. `not_verified` is neither
   * up to date nor free of known vulnerabilities.
   */
  evidence_status?: "verified" | "not_verified" | string;
  evidence_reason_code?: string;
  observed_at?: string;
  update_setting?: "ask" | "automatic" | "with_stackkits_releases" | string;
  /**
   * `updating` while the application is updated to `updating_to`, `automatic`
   * when Homelab installs `latest` by itself. Absent: the update waits for the
   * person.
   */
  update_state?: "updating" | "automatic" | string;
  updating_to?: string;
  latest_digest?: string;
  /** The offered version is checked (tested) by kombify. */
  tested?: boolean;
  release_notes_url?: string;
  /** kombify's opinion on the offered version. */
  recommendation?: ApplicationRecommendation;
  newer_versions?: ApplicationVersionOffer[];
  advisories?: ApplicationAdvisory[];
  security_fix?: ApplicationVersionOffer & { advisories: string[] };
  /** Set when this service is a database kombify knows the lines of. */
  database?: DatabaseVersionFact;
}

/** How long a running database is maintained and which version comes next. */
export interface DatabaseVersionFact {
  name: string;
  /** The product of the image, for example `postgresql`. */
  product?: string;
  /** StackKits can move the data of this product to another version. */
  guided_move?: boolean;
  current: string;
  /** End of support of the running release line; absent when unknown. */
  supported_until?: string;
  newer_versions?: ApplicationVersionOffer[];
}

export interface ApplicationVersionOffer {
  version: string;
  digest?: string;
  tested: boolean;
  release_notes_url?: string;
  published_at?: string;
  recommendation?: ApplicationRecommendation;
}

/** kombify's opinion on moving the installed application to one version. */
export interface ApplicationRecommendation {
  verdict: "recommended" | "wait" | "not_recommended" | string;
  reason:
    | "checked"
    | "security_fix"
    | "settled"
    | "too_new"
    | "age_unknown"
    | "major"
    | "pre_release"
    | "vulnerable"
    | "end_of_support"
    | string;
  step: "patch" | "minor" | "major" | string;
  available_since?: string;
  /** When a version that is too new is recommended. */
  settled_at?: string;
}

export interface ApplicationAdvisory {
  id: string;
  severity: "critical" | "high" | "medium" | "low" | "unknown" | string;
  cvss?: number;
  fixed_version?: string;
  url: string;
  /** `installed` when evaluated against the running version, else `unknown`. */
  affects: "installed" | "unknown" | string;
  high: boolean;
}

/** Where the backend says a service runs; `serverless` is not emitted. */
export type ServicePlacementClass = "local" | "cloud" | "managed" | "unknown";
