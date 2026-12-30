/**
 * kombify-Homelab API - Unifier & StackKits
 *
 * API functions for interacting with the Unifier engine, StackKits, and Add-Ons.
 * The Unifier validates kombination specs, resolves defaults, and analyzes requirements.
 */

import type { AdoptionRoute } from "./services/stack-it";
import { fetchApi } from "./client";

// ============================================================================
// StackKit & Add-On Types
// ============================================================================

/**
 * Information about a StackKit
 */
export interface StackKitModeInfo {
  description?: string;
  templateDir?: string;
  engine?: string;
  requires?: string[];
  recommendedFor?: string[];
}

export interface StackKitServicesInfo {
  required?: string[];
  recommended?: string[];
  available?: string[];
}

export interface StackKitInfo {
  name: string;
  displayName: string;
  version: string;
  description: string;
  author?: string;
  license?: string;
  tags: string[];
  deprecated: boolean;
  features?: string[];
  supportedOS?: string[];
  services?: StackKitServicesInfo;
  modes?: Record<string, StackKitModeInfo>;
}

/**
 * Information about an Add-On
 */
export interface AddonInfo {
  name: string;
  displayName: string;
  description: string;
  priority?: number;
}

// ============================================================================
// Validation Types
// ============================================================================

/**
 * Validation error from the Unifier
 */
export interface ValidationError {
  path: string;
  code: string;
  message: string;
}

/**
 * Result of spec validation
 */
export interface ValidationResult {
  valid: boolean;
  errors: ValidationError[];
}

export interface EnvironmentGap {
  code: string;
  message: string;
  severity?: string;
  blocking?: boolean;
  source?: string;
}

export interface DecisionGuidance {
  code: string;
  level?: string;
  message: string;
  surface?: string;
}

export interface DecisionContext {
  apiVersion?: string;
  kind?: string;
  intentRef?: {
    name?: string;
    stackId?: string;
    sourceFile?: string;
    sourceHash?: string;
  };
  channel?: string;
  source?: string;
  constraints?: Array<{
    key: string;
    value?: string;
    source?: string;
    required?: boolean;
  }>;
  environment?: {
    snapshotId?: string;
    computeNodes?: unknown[];
    accessEndpoints?: unknown[];
    assets?: unknown[];
    networkSignals?: unknown[];
    tlsSignals?: unknown[];
    reachability?: unknown[];
    preCheckResults?: unknown[];
    source?: string;
  };
  operator?: {
    score: number;
    band?: string;
    confidence?: number;
    source?: string;
    evidence?: Array<{ signal: string; weight?: number; source?: string }>;
    updatedAt?: string;
  };
}

export interface DecisionTrace {
  selectedStackKit?: string;
  stackKitProfile?: string;
  foundation?: string;
  addons?: string[];
  deploymentMode?: string;
  computeTier?: string;
  paas?: string;
  reasons?: Array<{ code: string; message: string; source?: string }>;
  blockingGaps?: EnvironmentGap[];
  guidance?: DecisionGuidance[];
  decisionContextHash?: string;
}

export type WizardRecommendationStatus =
  "ready" | "incomplete" | "stale" | "degraded";

export interface WizardRecommendationRequest {
  smart_home_context?: SmartHomeContext;
  smart_home_settings?: Record<string, string | boolean>;
  existing_server_id?: string;
  goals: string[];
  services: string[];
  deployment_lane: "saas" | "self-hosted";
  provider_id?: string;
  surface: "easy";
  /** "all" asks which of `available_goals` the full-homelab template preselects. */
  selection_intent?: "all";
  available_goals?: string[];
  server_fit?:
    | { provider_id: string; offering_id: string; source?: string }
    | {
        server_id?: string;
        source?: "guard" | "ssh" | "substrate" | "install-command" | "existing";
        host?: string;
        observed_capacity?: {
          cpu_cores?: number;
          memory_mb?: number;
          disk_gb?: number;
          free_disk_gb?: number;
          architecture?: string;
          amd64_level?: number;
          source?: string;
          observed_at?: string;
          stale?: boolean;
          usage_observed?: boolean;
        };
      };
  compute_profile?: string;
  use_case_settings?: Record<string, Record<string, string | boolean>>;
  use_case_capabilities?: Record<string, Record<string, string>>;
  /** The size of a server that is not enrolled (a hypervisor guest); advisory planning evidence. */
  server_capacity?: { ram_mb: number; cpu_cores?: number; disk_gb?: number };
  /** The managed size; the backend sizes it through the provider's package. */
  runtime_offering_id?: string;
  /** The kit the server will run (`cloud-kit`, `basement-kit`): its core needs differ. */
  kit_slug?: string;
}

/**
 * Advice on whether the selected use cases fit the chosen server. All memory is
 * MiB; it never gates a run (a use case that cannot be installed fails alone
 * at rollout). `unknown` means the released facts or the server size are missing.
 */
export interface WizardCapacityDriver {
  goal: string;
  code: string;
  setting?: string;
  value?: string;
  ram_mb?: number;
}

export interface WizardCapacity {
  status: "fits" | "warning" | "unknown";
  advisory: true;
  source: string;
  model: string;
  available_ram_mb: number;
  required_ram_mb: number;
  resident_ram_mb: number;
  /** Null while a peak is unknown, never a made-up zero. */
  working_increment_ram_mb: number | null;
  concurrent_workloads: number;
  /** A sizing requirement, not a size a provider sells. */
  suggested_ram_mb: number;
  /**
   * The provider's own offering (its real package, never the generic offering
   * row) that carries the selection, and the memory that package really has.
   */
  suggested_offering_id?: string;
  suggested_offering_ram_mb?: number;
  /** Use cases whose omission makes the selection fit. */
  omit_goals: string[];
  reasons: Array<{ code: string; message: string; source?: string }>;
  per_use_case?: Array<{
    goal: string;
    resident_ram_mb: number;
    working_increment_ram_mb: number | null;
    required_ram_mb: number;
  }>;
  drivers?: WizardCapacityDriver[];
}

/** Server guidance for a selection; never blocks one. */
export interface WizardSelectionGuidance {
  preselect?: string[];
  withheld?: Array<{ goal: string; code: string }>;
  context: string[];
  tip?: { code: string; params?: Record<string, number> };
}

export interface WizardRecommendation {
  id: string;
  stackkit: string;
  rank: number;
  score: number;
  recommended: boolean;
  reasons: Array<{ code: string; message: string; source?: string }>;
  alternatives: string[];
  deep_link: {
    step: string;
    section?: string;
  };
}

export interface ServerFitReason {
  code: string;
  workload?: string;
  module?: string;
  goal?: string;
  required?: number;
  available?: number;
  unit?: string;
}

export interface ServerFitBudget {
  kit_slug?: string;
  base_cpu_cores: number;
  base_ram_gib: number;
  base_storage_gb: number;
  workload_cpu_cores: number;
  workload_ram_gib: number;
  workload_storage_gb: number;
  total_cpu_cores: number;
  total_ram_gib: number;
  total_storage_gb: number;
  data_volume_storage_gb?: number;
  kit_floor_cpu_cores?: number;
  kit_floor_ram_gib?: number;
  kit_floor_storage_gb?: number;
  external_data_volume_gb?: number;
  external_data_mount?: string;
}

export interface ServerFitRecovery {
  action:
    | "switch_offering"
    | "switch_provider"
    | "use_owned_server"
    | "switch_profile"
    | "omit_use_case"
    | "refresh_inventory"
    | "review_selection";
  reason_code?: string;
  provider_id?: string;
  offering_id?: string;
  offering_name?: string;
  offering_sku?: string;
  offering_memory_mb?: number;
  server_id?: string;
  server_name?: string;
  profile?: string;
  goal?: string;
}

export interface ServerFit {
  status: "fits" | "tight" | "does_not_fit" | "pending" | "unknown" | "stale";
  scope?: string;
  evidence: "projected" | "observed";
  capacity_origin?: "catalog_sku" | "observed_inventory" | "unmeasured";
  inventory_source?: "catalog_sku" | "guard" | "ssh" | "substrate" | "unknown";
  inventory_revision?: string;
  pending_reason?: string;
  refusal_class?:
    | "hardware_fit"
    | "unsupported_runtime"
    | "unavailable_provider"
    | "entitlement";
  provider_id?: string;
  offering_id?: string;
  server_id?: string;
  template?: string;
  sku?: string;
  location?: string;
  catalog_source?: string;
  budget?: ServerFitBudget;
  recovery?: ServerFitRecovery;
  specs: {
    cpu_cores: number;
    memory_mb: number;
    disk_gb: number;
    architecture?: string;
    amd64_level?: number;
  };
  memory_peak:
    | { status: "available"; estimated_gib: number; available_gib: number; warning: boolean }
    | { status: "unknown"; warning: false };
  deficits: ServerFitReason[];
  unknowns: ServerFitReason[];
  advisories?: ServerFitReason[];
}

export interface DocumentsMediaWorkloadEnvelope {
  supported_playback_modes: string[];
  max_concurrent_workloads: number;
  min_root_disk_gb: number;
  backup_working_space_gb: number;
  requires_full_immich: boolean;
}

export interface ProStarterAlternative {
  kind:
    | "switch_profile"
    | "switch_offering"
    | "switch_provider"
    | "use_owned_server"
    | "defer_goal";
  goal?: string;
  profile?: string;
  provider_id?: string;
  offering_id?: string;
  offering_sku?: string;
  server_id?: string;
  server_name?: string;
  requires_confirmation: boolean;
  lost_functions?: string[];
  settings?: Record<string, string | boolean>;
}

export interface ProStarterEvaluation {
  id: string;
  recommended_full: boolean;
  starts_with: string[];
  deferred_goals?: string[];
  default_settings?: Record<string, Record<string, string | boolean>>;
  requires_confirmation?: boolean;
  confirmation_reasons?: string[];
  fit?: ServerFit;
  alternatives?: ProStarterAlternative[];
  workload_envelope?: DocumentsMediaWorkloadEnvelope;
}

export type AppSpectrumTier = "first_class" | "known_catalog" | "custom_app";

export interface DetectedExistingAppLogo {
  url: string;
  light_url?: string;
  dark_url?: string;
  source: string;
}

/** The installation an entry stands for; `binding` changes when its container is replaced. */
export interface DetectedAppSource {
  ref: string;
  /** Observed container or unit, for people; `ref` is what selects. */
  name?: string;
  /** Observed runtime, for people: tells two of one name on one server apart. */
  platform?: string;
  server_id: string;
  binding?: string;
  profile: "container" | "haos" | "supervised" | "unknown";
  profile_evidence?: "image" | "host_os";
  version?: string;
  version_evidence?: "image_label" | "image_tag";
  provenance: "guard_inventory";
  inventory_revision: number;
  observed_at?: string;
  state: "current" | "stale";
}

export interface DetectedExistingApp {
  service_id: string;
  app_id: string;
  display_name: string;
  spectrum_tier: AppSpectrumTier;
  use_case_slug?: string;
  first_class_package?: string;
  adoption_mode: AdoptionRoute["mode"];
  adoption_reason_code?: AdoptionRoute["reason_code"];
  adoption_profile_ref?: string;
  container_id?: string;
  compose_project?: string;
  icon_url?: string;
  logo?: DetectedExistingAppLogo;
  vendor_name?: string;
  docs_url?: string;
  homepage_url?: string;
  ports?: number[];
  source: DetectedAppSource;
}

/** Release authoring input. Hardware, final placement and execution are separate. */
export interface SetupPreview {
  release: string;
  catalog_sha256: string;
  goals: Record<string, {
    status: "planned" | "saved" | "pending" | "decision";
    applications?: string[];
  }>;
}

/**
 * How far the search for applications on the named existing server reaches.
 * Only a complete one makes a missing application mean it does not run there.
 */
export type ExistingAppSearch = "complete" | "incomplete" | "unavailable";

export interface WizardRecommendationResult {
  setup_preview?: SetupPreview;
  server_fit?: ServerFit;
  pro_starters?: Record<string, ProStarterEvaluation>;
  smart_home_recommendation?: SmartHomeRecommendation;
  detected_existing_apps?: DetectedExistingApp[];
  /** Absent when no existing server is named. */
  existing_app_search?: ExistingAppSearch;
  status: WizardRecommendationStatus;
  generated_at: string;
  decision_context?: DecisionContext;
  decision_context_hash?: string;
  catalog_source: string;
  missing_inputs: string[];
  stale_inputs: string[];
  recommendations: WizardRecommendation[];
  selection?: WizardSelectionGuidance;
  capacity?: WizardCapacity;
}

export interface SmartHomeContext {
  existing?: boolean;
  auto_detected?: boolean;
  proxmox_available?: boolean;
  lan_reachable?: boolean;
  cpu?: number;
  memory_mib?: number;
  disk_gib?: number;
  needs_radio?: boolean;
}
export interface SmartHomeRecommendation {
  operating_form?: "container" | "haos";
  management_scope: "observed" | "managed";
  auto_detected?: boolean;
  reasons: string[];
  requirements: string[];
  capabilities: Record<string, string[]>;
}

// ============================================================================
// Pipeline Types
// ============================================================================

/**
 * Pipeline stage information
 */
export interface PipelineStage {
  name: string;
  status:
    "pending" | "running" | "success" | "completed" | "failed" | "skipped";
  duration_ms?: number;
  error?: string;
}

/**
 * Result of pipeline validation
 */
export interface PipelineValidationResult {
  valid: boolean;
  resolved_stackkit: string;
  detected_addons: string[];
  stages: PipelineStage[];
  errors?: ValidationError[];
}

// ============================================================================
// Requirements Analysis Types (from Unifier)
// ============================================================================

/**
 * Hardware/node requirements for a StackKit
 */
export interface WorkerRequirements {
  minCloudServers: number;
  minLocalServers: number;
  minRAM: number;
  minCPU: number;
  specialRequirements?: string[];
}

/**
 * A credential that must be provided before provisioning
 */
export interface CredentialRequirement {
  key: string;
  label: string;
  description: string;
  required: boolean;
  type: string;
  helpUrl?: string;
}

/**
 * A pre-check that must pass before provisioning
 */
export interface PreCheckDefinition {
  type: string;
  description: string;
  minVersion?: string;
  blocking: boolean;
}

/**
 * Full requirements specification returned by the Unifier analyze endpoint.
 * This tells the frontend what the user needs to provide/configure before provisioning.
 */
export interface RequirementsSpec {
  apiVersion?: string;
  kind?: string;
  decisionContext?: DecisionContext;
  decisionContextHash?: string;
  decisionTrace?: DecisionTrace;
  decisionTraceHash?: string;
  stackKit: string;
  detectedAddons?: string[];
  requiredWorkers: WorkerRequirements;
  requiredCredentials?: CredentialRequirement[];
  requiredPreChecks?: PreCheckDefinition[];
  environmentGaps?: EnvironmentGap[];
  guidance?: DecisionGuidance[];
  appliedDefaults?: Record<string, unknown>;
  description: string;
  intentName?: string;
}

// ============================================================================
// StackKit & Add-On API Functions
// ============================================================================

/**
 * List all available StackKits
 */
export async function listStackKits(): Promise<StackKitInfo[]> {
  const res = await fetchApi<StackKitInfo[]>("/api/v1/stackkits");
  return res.data;
}

/**
 * List all available Add-Ons
 */
export async function listAddons(): Promise<AddonInfo[]> {
  const res = await fetchApi<{ addons: AddonInfo[]; count: number }>(
    "/api/v1/addons",
  );
  return res.data.addons;
}

/**
 * Get information about a specific StackKit
 */
export async function getStackKitInfo(name: string): Promise<StackKitInfo> {
  const res = await fetchApi<StackKitInfo>(
    `/api/v1/stackkits/${encodeURIComponent(name)}`,
  );
  return res.data;
}

// ============================================================================
// Unifier Validation API Functions
// ============================================================================

/**
 * Validate a kombination spec against the Unifier
 * @param spec - The kombination spec object (from wizard draft)
 * @param kitName - Optional StackKit name to validate against
 */
export async function validateSpec(
  spec: unknown,
  kitName?: string,
): Promise<ValidationResult> {
  const body: { spec: unknown; kit?: string } = { spec };
  if (kitName) {
    body.kit = kitName;
  }
  const res = await fetchApi<ValidationResult>("/api/v1/unifier/validate", {
    method: "POST",
    body: JSON.stringify(body),
  });
  return res.data;
}

/**
 * Unify/resolve a kombination spec (apply defaults, resolve references)
 * @param spec - The kombination spec object
 */
export async function unifySpec(spec: unknown): Promise<{ unified: unknown }> {
  const res = await fetchApi<{ unified: unknown }>("/api/v1/unifier/unify", {
    method: "POST",
    body: JSON.stringify({ spec }),
  });
  return res.data;
}

// ============================================================================
// Pipeline API Functions
// ============================================================================

/**
 * Validate spec through the full pipeline (NEW)
 * Returns detailed stage information and auto-resolved StackKit
 * @param spec - The kombination spec (YAML string or object)
 */
export async function validatePipeline(
  spec: unknown,
): Promise<PipelineValidationResult> {
  // If spec is an object, convert to YAML-like JSON for the backend
  const body = typeof spec === "string" ? spec : JSON.stringify(spec);
  const contentType =
    typeof spec === "string" ? "application/yaml" : "application/json";

  const res = await fetchApi<PipelineValidationResult>(
    "/api/v1/unifier/pipeline/validate",
    {
      method: "POST",
      headers: {
        "Content-Type": contentType,
      },
      body,
    },
  );

  return res.data;
}

/**
 * Ask the authenticated Homelab recommendation authority to evaluate the
 * current Wizard answers. The closed request deliberately carries no
 * StackKit, tenant, subject, or DecisionContext override.
 */
export async function recommendWizard(
  request: WizardRecommendationRequest,
  signal?: AbortSignal,
): Promise<WizardRecommendationResult> {
  const res = await fetchApi<WizardRecommendationResult>(
    "/api/v1/unifier/recommendations",
    {
      method: "POST",
      body: JSON.stringify(request),
      signal,
      timeoutMs: 15_000,
    },
  );
  return res.data;
}

// ============================================================================
// Requirements Analysis API
// ============================================================================

/**
 * Analyze a kombination spec to determine requirements before provisioning.
 * Returns what workers, credentials, and pre-checks are needed.
 *
 * @param spec - The kombination spec (YAML string or object)
 * @returns RequirementsSpec with all information needed for the checklist UI
 */
export async function analyzeRequirements(
  spec: unknown,
): Promise<RequirementsSpec> {
  const body = typeof spec === "string" ? spec : JSON.stringify(spec);
  const contentType =
    typeof spec === "string" ? "application/yaml" : "application/json";

  const res = await fetchApi<RequirementsSpec>("/api/v1/unifier/analyze", {
    method: "POST",
    headers: {
      "Content-Type": contentType,
    },
    body,
  });

  return res.data;
}
