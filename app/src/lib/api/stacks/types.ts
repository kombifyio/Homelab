// ============================================================================
// StackKit deployment types
// ============================================================================

export interface KitDeployment {
  id: string;
  /** Canonical Homelab identity for this StackKit rollout. */
  kit_deployment_id: string;
  /** Owner-scoped Homelab umbrella containing this rollout. */
  homelab_id?: string;
  /** StackKits catalog identity selected for this rollout. */
  stackkit_id?: string;
  /** StackKits-owned StackSpec/ResolvedPlan stackId, when already bound. */
  stackkit_instance_id?: string;
  name: string;
  provider: string;
  state: string;
  status?: string;
  /** A rollout already brought this homelab up; its first setup is over. */
  home_runs?: boolean;
  /** Language and time zone the home was set up for; absent while it has none of its own. */
  region?: { language: string; time_zone: string };
  services: string[];
  /** Desired application workloads projected from the validated StackSpec v2. */
  desired_workloads?: Array<{ id: string; alternative?: string }>;
  /** Authority used for desired_workloads; absent on legacy deployments. */
  workload_selection_source?: string;
  server_ip?: string;
  runtime_phase?: string;
  server_mode?: string;
  runtime_lane?: string;
  runtime_offering_id?: string;
  provider_id?: string;
  /** Historical non-authoritative provider label. */
  lease_provider?: string;
  ionos_datacenter?: string;
  provider_region?: string;
  simulate_provider_id?: string;
  simulate_node_lifecycle?: string;
  lease_id?: string;
  desired_state?: string;
  billing_mode?: string;
  billing_cadence?: string;
  catalog_ref?: string;
  stackkit_catalog_ref?: string;
  verification_status?: string;
  server_provisioning_mode?: string;
  server_connection_mode?: string;
  server_remote_host_present?: boolean;
  server_remote_user_present?: boolean;
  server_remote_auth_method?: string;
  server_remote_credential_ref?: string;
  server_remote_use_sudo?: boolean;
  server_install_command_required?: boolean;
  /** Row served from the retired legacy store; shown with a "Legacy" label. */
  legacy?: boolean;
  /** Protected public-demo anchor stack; destroy is disabled for it. */
  demo_anchor?: boolean;
  /** A Modern Homelab's connection between home and cloud (S7). */
  federation_link?: KitDeploymentFederationLink;
  created_at: string;
  updated_at: string;
}

/**
 * What the homelab header shows for a Modern Homelab's connection, decided
 * by the server: connected only with a recent verified check and both
 * servers online.
 */
export interface KitDeploymentFederationLink {
  status: "connected" | "checking" | "disconnected" | "needs_person";
  reason_code: string;
  server_id: string;
  server_name: string;
  observed_at: string;
  /** The Cloud server's confirmation at home (S6a2); absent when unknown. */
  member?: KitDeploymentMemberConfirmation;
}

/**
 * How far the person's confirmation of the Cloud server at home got:
 * waiting (with the last attempt's reason), awaiting_approval (with the code
 * the home server's Hub shows), confirming or installed (no person needed),
 * joined.
 */
export interface KitDeploymentMemberConfirmation {
  state:
    | "waiting"
    | "awaiting_approval"
    | "confirming"
    | "installed"
    | "joined";
  code?: string;
  reason_code?: string;
  /** The server the reason names, when it is known. */
  server_name?: string;
  job_id?: string;
}

export interface StackJobAcceptedResponse {
  success: boolean;
  message: string;
  job_id: string;
}

export type StackKitLifecycleOperation =
  | "plan"
  | "apply"
  | "verify"
  | "upgrade"
  | "drift_detect"
  | "drift_reconcile"
  | "advanced_change_set"
  | "rollback"
  | "restore_drill";

export type StackKitBackupOperation =
  | "backup_run"
  | "backup_configure"
  | "backup_status"
  | "backup_restore"
  | "backup_restore_activate"
  | "backup_restore_recover";

export interface StackKitLifecycleRequest {
  operation: StackKitLifecycleOperation | StackKitBackupOperation;
  agent_id: string;
  target_release?: string;
  /** Canonical proposed StackSpec; validation and execution remain node-owned. */
  candidate_spec?: Record<string, unknown>;
  rollback_target_ref?: string;
  owner_approved?: boolean;
  snapshot_anchor_id?: string;
  restore_result_id?: string;
  activation_operation_id?: string;
  restore_plan_hash?: string;
}

export interface StackKitLifecycleAcceptedResponse {
  job_id: string;
  kit_deployment_id: string;
  agent_id: string;
  operation: StackKitLifecycleOperation | StackKitBackupOperation;
  status: string;
  message?: string;
}

export interface ResumeStackEnrollmentRequest {
  job_id: string;
  lease_id: string;
}

export interface ResumeRemoteEnrollmentRequest {
  pairing_job_id?: string;
  password?: string;
  /** Hosted: rebind the stack to another Wallet server access item. */
  ssh_wallet_item_id?: string;
}

export interface ResumeRemoteEnrollmentResponse {
  success?: boolean;
  message?: string;
  kit_deployment_id?: string;
  pairing_job_id?: string;
  planned_server_id?: string;
  server_remote_host?: string;
  server_remote_user?: string;
  server_remote_port?: number;
  server_remote_auth_method?: string;
  server_remote_credential_ref?: string;
}

export interface StackRolloutContinuationResponse extends StackJobAcceptedResponse {
  kit_deployment_id: string;
  source_job_id: string;
  lease_id: string;
  server_id: string;
  idempotent_replay: boolean;
  provider_vm_create_requested: false;
  bootstrap_token?: string;
  bootstrap_token_expires_at?: string;
  owner_spec_endpoint?: string;
  owner_spec_scopes?: string[];
}

export interface RetryStackRolloutRequest {
  /** The failed deploy job; omitted only for a privileged route settlement. */
  source_job_id?: string;
  /**
   * The managed lease of the failed rollout. A Modern Homelab omits it when
   * neither server was rented; the retry is then bound to the recorded servers.
   */
  lease_id?: string;
  candidate_spec?: Record<string, unknown>;
  owner_approved?: boolean;
  /** The owner's answer to a `first_setup_approval_required` refusal. */
  first_setup_approval?: DeployStackFirstSetupRequest["first_setup_approval"];
}

/** What one privileged route settlement changes for one access policy. */
export interface PrivilegedRouteNotice {
  access_policy_ref: string;
  choice: "local-only" | "keep-remote" | string;
  routes: Array<{ route_ref: string; host?: string }> | null;
  ends_outside_reach: boolean;
  summary: string;
}

export interface PrivilegedRouteOption {
  choice: "local-only" | "keep-remote" | string;
  /** The exact settled StackSpec the owner submits through retry-rollout. */
  candidate_spec: Record<string, unknown>;
  notices: PrivilegedRouteNotice[];
  fresh_second_factor: boolean;
  /** Each setting the candidate corrects. */
  changes: StackSpecFieldChange[] | null;
  /**
   * Whether the installed StackKits release puts this candidate in place of
   * the stored StackSpec; "unverified" when it could not be asked,
   * "not_applied" when Homelab has no applied setup of the server on record,
   * "on_server" when only the server itself can take this choice.
   */
  correction:
    | "ready"
    | "not_supported"
    | "unverified"
    | "not_applied"
    | "on_server"
    | string;
}

/** Without `stored` the setting is new, without `proposed` it is dropped. */
export interface StackSpecFieldChange {
  field: string;
  stored?: unknown;
  proposed?: unknown;
}

/**
 * The owner decision a stack saved before the owner opt-in rule for privileged
 * routes still needs; until it is taken every other change is refused.
 */
export interface PrivilegedRouteDecision {
  access_policy_refs: string[];
  /** Every stored setting the current release does not accept. */
  refused_fields: string[] | null;
  options: PrivilegedRouteOption[];
  /** Set while the server has not applied a choice already sent to it. */
  attempt?: "running" | "failed" | string;
}

/**
 * What the owner decides after a rollback that kept the saved setup, which
 * still contains the undone change; until then nothing applies that setup.
 */
export interface SavedSetupDecision {
  reason_code: string;
  message: string;
  /** Names the setup saved now; the confirmation repeats it. */
  spec_sha256: string;
}

export interface RepairStackComponentRequest {
  component: string;
}

export interface RepairStackComponentResponse {
  job_id: string;
}

export interface StackPruneCandidate {
  resource_type: "stack_projection" | "worker_projection";
  id: string;
  name: string;
  class: string;
  reason: string;
}

export interface StackPruneResponse {
  mode: "dry_run" | "apply";
  message: string;
  digest: string;
  candidates: StackPruneCandidate[];
  applied: {
    stacks: number;
    workers: number;
    total: number;
  };
  warnings?: string[];
}

/** The server a provider really provisions for one offering. */
export interface MonthlyRuntimePackage {
  template?: string;
  sku?: string;
  vcpus?: number;
  memory_mb?: number;
  disk_gb?: number;
  region?: string;
}

/** One place managed servers are offered in; the size and its price are the same everywhere. */
export interface ManagedServerLocation {
  id: string;
  /** ISO 3166-1 alpha-2. */
  country_code: string;
  place: string;
  /** Whether the servers here stand inside the European Union. */
  eu: boolean;
  /** The location of an order that names none. */
  default?: boolean;
  /** Provider id to its region here; a provider that is absent does not build here. */
  provider_regions: Record<string, string>;
}

export interface MonthlyRuntimeOffering {
  id: string;
  name: string;
  billing_cadence: string;
  image?: string;
  /** Provider id to the package it provisions; absent where it has none for this offering. */
  provider_packages?: Record<string, MonthlyRuntimePackage>;
  /** Every provider of this offering, default first. */
  provider_order?: string[];
  /** Every place this account can choose, default first. */
  locations?: ManagedServerLocation[];
}

export interface MonthlyRuntimeStatus {
  tenant_id?: string;
  lease_id: string;
  action?: string;
  runtime_offering_id?: string;
  desired_state?: string;
  observed_state?: string;
  lease_state?: string;
  lease_reason?: string;
  enrollment_status?: string;
  ssh_enabled?: boolean;
  status?: {
    id?: string;
    state?: string;
    public_ip?: string;
    ssh_enabled?: boolean;
  } | null;
  ssh?: {
    host?: string;
    port?: number;
    user?: string;
    enabled?: boolean;
  } | null;
  /** Ledger view of the latest start/stop of this resource generation. */
  power?: {
    operation_id: string;
    desired_power_state: "running" | "stopped";
    status: "pending" | "succeeded" | "failed";
    phase: string;
    reason_code?: string;
    retryable?: boolean;
  } | null;
  /** Node-verified outcome of an SSH enable/disable. */
  ssh_access?: {
    enabled: boolean;
    owner_keys_installed: number;
    owner_keys_removed: number;
    owner_keys_present: number;
  } | null;
  /** What a reconnect did to recover the Guard session. */
  reconnect?: {
    agent_restarted: boolean;
    connection_state?: string;
  } | null;
}

export interface MonthlyRuntimeActionOptions {
  force?: boolean;
}

export interface DeployStackSettlementRequest {
  candidate_spec: Record<string, unknown>;
  owner_approved: boolean;
}

/** The owner's answer to the changes shown for a server in use (first setup). */
export interface DeployStackFirstSetupRequest {
  first_setup_approval: { digest: string; approve_by: string };
}

/** What a deletion does to the homelab's servers. */
export type ServerDisposition = "kept" | "deleted";

/** Versioned advance Home Assistant copies warning shown before ending a home. */
export const COPIES_WARNING_VERSION = "home-assistant-copies-v1" as const;

export type CopiesWarningVersion = typeof COPIES_WARNING_VERSION;

export interface DestroyStackOptions {
  /** Every offline server of the stack, by id, after the API asked for it. */
  confirmServerIds?: string[];
  /** Also give up the kombify.me address a detached homelab would keep. */
  releaseAddress?: boolean;
  /**
   * What the dialog told the owner happens to the servers. The backend refuses
   * with `server_disposition_changed` when it handles them the other way.
   */
  serverDisposition?: ServerDisposition;
  /**
   * Version of the Home Assistant copies warning that the signed-in owner
   * explicitly acknowledged in the UI for this exact homelab before dispatch.
   * Omit when no explicit personal acknowledgement was given.
   */
  copiesWarningVersion?: CopiesWarningVersion;
}

export interface OfflineStackServer {
  id: string;
  name: string;
  /** The owner detached it; what runs on it goes on. */
  disconnected?: boolean;
}

/** State of one removal step on one server of a Modern Homelab deletion. */
export type ModernTeardownStepState =
  | "pending"
  | "removed"
  | "none"
  | "gone"
  | "not_bound"
  | "failed";

/**
 * One server's row of a Modern Homelab deletion. `access` (the Cloud server's
 * access to the home network, revoked on the home server) is on the home row.
 */
export interface ModernTeardownServer {
  role: "home" | "cloud";
  serverId?: string;
  access?: ModernTeardownStepState;
  link: ModernTeardownStepState;
  workloads: ModernTeardownStepState;
  reason?: string;
}
