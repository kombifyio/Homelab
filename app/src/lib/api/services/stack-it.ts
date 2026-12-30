import type { ApplicationLink, ServiceCatalogLogo } from "./types";

/** The one way an existing installation can come under kombify; grants nothing. */
export interface AdoptionRoute {
  mode: "adopt_in_place" | "stack_it" | "connect_existing" | "unsupported";
  reason_code?:
    | "adoption_profile_missing"
    | "adoption_profile_not_executable"
    | "installation_type_not_operable"
    | "installation_type_not_proven"
    | "application_without_standard"
    | "application_part_of_known";
  application_id?: string;
  installation_type: "container" | "haos" | "supervised" | "unknown";
  version?: string;
  profile_ref?: string;
  profile_operations?: string[];
}

export interface StackItIntegrationOptions {
  security_observability: boolean;
  monitoring_integration: boolean;
}

export interface StackItAvailability {
  available: boolean;
  reason_code?: string;
  name?: string;
  state?: "stacked" | "restored" | "released" | string;
  retain_until?: string;
  restore_available: boolean;
  release_original_available: boolean;
  integration_options?: StackItIntegrationOptions;
}

export interface StackItPlanRow {
  /** Stable machine code; the dialog translates by code and values. */
  code: string;
  values?: Record<string, string>;
  field: string;
  status: "kept" | "changed" | "refused" | string;
  observed?: string;
  adopted?: string;
  reason?: string;
}

export interface StackItPublishedPort {
  hostIP?: string;
  hostPort: number;
  containerPort: number;
  protocol: string;
}

/** Secret-free projection of stackkit.own-application-adoption/v1. */
export interface StackItPlan {
  outcome: string;
  admissible: boolean;
  planDigest?: string;
  name?: string;
  containerName: string;
  rows: StackItPlanRow[];
  hiddenKeys: string[];
  secretKeys: string[];
  publishedPorts: StackItPublishedPort[];
  sourceImage?: string;
  sourceImages?: Record<string, string>;
  integrationOptions?: {
    securityObservability?: boolean;
    monitoringIntegration?: boolean;
  };
  data?: {
    source: string;
    mountPath: string;
    measured: boolean;
    bytes?: number;
    freeBytes?: number;
  };
  downtimeSeconds?: number;
  retainUntil?: string;
  notice: string;
}

export interface StackItPlanOverrides {
  own_application_name?: string;
  http_port?: number;
  no_outbound?: boolean;
  memory_mib?: number;
  cpus?: number;
  adopt_compose_project?: boolean;
  http_service?: string;
  security_observability?: boolean;
  monitoring_integration?: boolean;
}

export interface ServiceEnrichment {
  catalog_id?: string;
  display_name?: string;
  category?: string;
  brand_domain?: string;
  vendor_name?: string;
  homepage_url?: string;
  docs_url?: string;
  source_repo?: string;
  icon_url?: string;
  logo?: ServiceCatalogLogo;
  logo_removed?: boolean;
  web_port?: number;
  source: string;
}

export interface ApplicationAdoptionNotice {
  code: string;
  severity: "info" | "warning" | string;
  message: string;
}

export interface ApplicationAdoptionSource {
  containerId: string;
  imageDigest: string;
  configMount: string;
  sourceOrigin?: "compose" | "docker" | string;
  networkMode?: string;
  preservedDevices?: string[];
  hasCustomComponents?: boolean;
  hasExternalRecorder?: boolean;
  versionDrift?: boolean;
  observedImageDigest?: string;
}

/** One part of the installation, service outside it or setting its release accepts. */
export interface AdoptionDraftItem {
  kind:
    | "addon"
    | "custom_integration"
    | "community_package"
    | "database"
    | "network_storage"
    | "external_service"
    | "setting";
  id?: string;
  name?: string;
  version?: string;
  origin?: "official" | "community" | "local" | "hacs" | "manual";
  location?:
    | "installation"
    | "supervisor"
    | "same_host"
    | "other_host"
    | "network"
    | "internet";
  detail?: string;
  devices?: number;
  required?: boolean;
  /** Every value the installed release accepts for a setting. */
  allowed?: string[];
  min?: number;
  max?: number;
  /** Each field that is not stated, with the reason. */
  unknown?: Record<string, string>;
}

export interface AdoptionDraftValue {
  id: string;
  status: "observed" | "unknown";
  value?: string | string[] | boolean | number;
  reason_code?: string;
  source: "installation" | "guard_inventory" | "lifecycle_contract";
  observed_at?: string;
  validity?:
    | "until_source_changes"
    | "until_next_report"
    | "expired"
    | "unknown";
  items?: AdoptionDraftItem[];
}

/** One point only the person can settle. */
export interface AdoptionDraftDecision {
  id: string;
  kind: "collision" | "contradiction" | "preserve" | "unknown";
  reason_code: string;
  subject?: string[];
  choices: string[];
}

/** The editable proposal for taking over one existing Home Assistant in place. */
export interface AdoptionDraft {
  schema: string;
  digest: string;
  state: "current" | "stale";
  reason_code?: "source_changed" | "server_not_current";
  source_binding?: string;
  source_revision?: string;
  inventory_revision: number;
  observed_at?: string;
  /** Its configuration can be read on request; never permission to operate it. */
  readable: boolean;
  adoptable: boolean;
  consents: {
    read_configuration: "required" | "given";
    operate: "required";
    install_guard: "not_needed";
  };
  values: AdoptionDraftValue[];
  decisions: AdoptionDraftDecision[];
}

/** What one household owner agrees to; written by the server. */
export interface ApplicationAdoptionConsent {
  schema: "homelab.adoption-consent/v1";
  household_id: string;
  decided_by: string;
  service_id: string;
  server_id: string;
  container_id: string;
  installation_identity?: string;
  plan_id?: string;
  plan_digest: string;
  source_revision: string;
  draft_digest?: string;
  stackkits_release?: string;
  rights: string[];
  rights_end: "release";
  host_changes: { id: string; return: string }[];
  unchanged: string[];
  /** Bounds the approval and the start of its adoption, not the rights. */
  approve_by: string;
  supersedes?: string;
  /** When rights were last taken back. */
  narrowed_at?: string;
  digest: string;
  decided_at?: string;
}
export interface ApplicationAdoptionConsentState {
  service_id: string;
  status: "required" | "given";
  consent: ApplicationAdoptionConsent;
  /** Present while rights are taken back; approving it gives them again. */
  offer?: ApplicationAdoptionConsent;
}
export interface ApplicationAdoptionWithdrawal {
  plan_id: string;
  service_id: string;
  status: "withdrawn" | "not_started";
}
export interface ApplicationAdoptionPlan {
  draft?: AdoptionDraft | null;
  consent?: ApplicationAdoptionConsent | null;
  plan_id: string;
  service_id: string;
  status: string;
  error?: string;
  mode?: "adopt_in_place" | "stack_it";
  stack_plan?: StackItPlan;
  catalog_proposal?: ServiceEnrichment;
  assessment?: {
    planDigest: string;
    profileRef: string;
    mode: string;
    source: ApplicationAdoptionSource;
    preservedFields: string[];
    admittedOperations: string[];
    notices?: ApplicationAdoptionNotice[];
  };
}
/** A data checkpoint of an own application's tag update. */
export interface OwnApplicationCheckpoint {
  operation_id: string;
  state: string;
  retained_bytes: number;
  /** When the update took the copy. */
  at?: string;
}

export type OwnApplicationAction =
  | "status"
  | "logs"
  | "backup"
  | "start"
  | "stop"
  | "restart"
  | "update"
  | "rollback"
  | "remove"
  | "checkpoint_rollback"
  | "checkpoint_discard";

/** The reviewed changes an approval names (`action` of the execution). */
export type OwnApplicationExecuteAction = Exclude<
  OwnApplicationAction,
  "status" | "logs" | "backup"
>;

/** One known vulnerability of an installed operating-system package. */
export interface OwnApplicationFinding {
  id: string;
  advisory_id: string;
  package: string;
  installed: string;
  fixed_version?: string;
  severity: string;
  cvss?: number;
  high: boolean;
  url: string;
}

/** The package assessment of a stacked application (security observability). */
export interface OwnApplicationSecurity {
  status: "pending" | "assessed" | "not_assessable" | "unavailable";
  reason_code?: string;
  coverage?: {
    os?: string;
    assessed: { manager: string; ecosystem: string; packages: number }[];
    not_assessed?: string[];
  };
  counts?: { total: number; high: number; unrated: number };
  findings?: OwnApplicationFinding[];
  assessed_at?: string;
}

/** The registration of a stacked application in the node's monitoring. */
export interface OwnApplicationMonitoring {
  registered: boolean;
  monitoring?: string;
  reason_code?: string;
  at?: string;
}

/** What an own application is called and shown as; every field is optional. */
export interface OwnApplicationProfile {
  display_name?: string;
  summary?: string;
  /** The name of an icon on our asset host, never an address. */
  icon?: string;
  links?: ApplicationLink[];
}

/**
 * An application StackKits runs as an own application: adopted with Stack it
 * or created on the server.
 */
export interface OwnApplicationProjection {
  project_ref: string;
  name?: string;
  actions: OwnApplicationAction[];
  reason_code?: string;
  integration_options?: StackItIntegrationOptions;
  security?: OwnApplicationSecurity;
  monitoring?: OwnApplicationMonitoring;
  /** What a person set for it. */
  profile?: OwnApplicationProfile;
  /** What the catalog fills in where the profile is empty. */
  profile_defaults?: OwnApplicationProfile;
  status?: {
    name: string;
    state?: string;
    /** The version of the signed document, such as `homelab.own-application/v5`. */
    document_version?: string;
    image?: string;
    source_image?: string;
    /** The published image of every container, when there are several. */
    source_images?: Record<string, string>;
    /** The container people open, when there are several. */
    entry_service?: string;
    integration_options?: StackItIntegrationOptions;
    observed: boolean;
    containers?: { service: string; state: string; health?: string }[];
    checkpoint?: OwnApplicationCheckpoint;
    job_id: string;
    at: string;
  };
}

export type OwnApplicationOperation =
  | "status"
  | "logs"
  | "backup"
  | "review"
  | "update_review"
  | "checkpoint_rollback_review"
  | "checkpoint_discard_review";

export interface OwnApplicationOperationRequest {
  operation: OwnApplicationOperation;
  action?: "start" | "stop" | "restart" | "rollback" | "remove";
  image_tag?: string;
  allow_major?: boolean;
  checkpoint?: string;
  owner_approved?: boolean;
}

/** The projected node answer of one own application step. */
export interface OwnApplicationAnswer {
  operation?: string;
  outcome?: string;
  reason_code?: string;
  review_digest?: string;
  reviewed_action?: string;
  state?: string;
  image?: string;
  source_image?: string;
  integration_options?: StackItIntegrationOptions;
  logs?: string;
  allow_major?: boolean;
  target_check?: string;
  /** The container a tag update replaces, when there are several. */
  service?: string;
  prior?: { image?: string; version?: string; resolved_image?: string };
  target?: { image?: string; version?: string; resolved_image?: string };
  checkpoint?: OwnApplicationCheckpoint;
  replaces_checkpoint?: OwnApplicationCheckpoint;
  snapshot_id?: string;
  /** The data volumes a removal leaves on the server and in its backup. */
  kept_volumes?: string[];
}

export interface OwnApplicationJob {
  job_id: string;
  service_id: string;
  operation: string;
  status: string;
  result?: OwnApplicationAnswer;
  error?: string;
}
