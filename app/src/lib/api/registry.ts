import { fetchApi } from "./client";
import {
  normalizeServerOutcome,
  type ServerOutcome,
} from "#lib/support/server-outcome.js";

/**
 * Canonical server read model (`GET /api/v1/servers`, `GET /api/v1/servers/{id}`).
 *
 * These routes return the PERSISTED aggregate head written by the registry
 * sweeper. Nothing here recomputes freshness or health at read time — the
 * client must never re-derive a state the backend did not persist
 * (kombify-Techstack-nzy1.4 / #577).
 */
export type CanonicalLifecycleState =
  | "planned"
  | "provisioning"
  | "enrolling"
  | "active"
  | "failed"
  | "decommissioning"
  | "decommissioned"
  | string;

export type CanonicalConnectionState =
  | "pending"
  | "connecting"
  | "connected"
  | "degraded"
  | "stale"
  | "offline"
  | "revoked"
  | string;

export type CanonicalHealthState =
  "unknown" | "healthy" | "degraded" | "unhealthy" | string;

export interface CanonicalServerChannel {
  type: string;
  role: string;
  state: string;
  endpoint_ref?: string;
  observed_at?: string;
  metadata?: Record<string, unknown>;
}

export interface CanonicalServerLifecycle {
  state: CanonicalLifecycleState;
  desired_state: string;
  ended_at?: string;
}

export interface CanonicalServerConnection {
  state: CanonicalConnectionState;
  reason_code?: string;
  changed_at: string;
  last_heartbeat_at?: string;
  staleness_seconds?: number;
}

export interface CanonicalServerHealth {
  state: CanonicalHealthState;
  /**
   * Why a healthy, connected machine does not count as healthy:
   * `application_down` when an application of this server is down.
   */
  reason_code?: "application_down" | string;
  observed_at?: string;
}

export interface CanonicalServerProvider {
  lease_id?: string;
  ref?: string;
  id?: string;
  target_ref?: string;
}

export interface CanonicalRuntimeTargetEvidence {
  ref?: string;
  observed_at?: string;
  freshness: {
    state: "recorded" | "unknown" | string;
    age_seconds?: number;
  };
}

/** One kombify Guard reach registration; `reason_code` names why it is not registered. */
export interface CanonicalGuardReachTarget {
  state: "pending" | "registered" | "failed" | "revoked" | "not_enabled";
  /**
   * Whether readiness holds the server to this target: kombify_me applies only
   * to an owner-published server, connect to every server of a tenant with a
   * Connect namespace (published or private).
   */
  applicability?: "applicable" | "not_applicable";
  /** kombify.me address, set on the kombify_me target once registered. */
  address?: string;
  /** Connect homelab-node id, set on the connect target once registered. */
  node_id?: string;
  reason_code?: string;
}

/** Whether the owner's assistant may act for them on a server. */
export interface CanonicalAgentLink {
  state:
    | "preparing"
    | "awaiting_confirmation"
    | "not_confirmed"
    | "linked"
    | "failed"
    | "withdrawal_open";
  /**
   * Fixed code of what stopped a failed link, and of what a linked or not
   * confirmed one still needs.
   */
  reason_code?: string;
  updated_at?: string;
}

/**
 * kombify Guard reach as the control plane persisted it. `ready` is the
 * "Reachable and governed" state; nothing here is derived client-side, and a
 * missing section means the deployment has no Cloud connection.
 */
export interface CanonicalGuardReach {
  state:
    "not_enrolled" | "pending" | "failed" | "ready" | "revoked" | "not_enabled";
  generation?: number;
  /** The owner's publication choice; nothing is published until enabled. */
  public?: {
    enabled: boolean;
    service?: string;
    scheme?: string;
    target_port?: number;
  };
  kombify_me: CanonicalGuardReachTarget;
  connect: CanonicalGuardReachTarget;
  relay?: {
    state: "connecting" | "connected" | "denied" | "stopped";
    reason_code?: string;
    reported_at?: string;
  };
  agent_link?: CanonicalAgentLink;
  updated_at: string;
}

/** One host security control that is not compliant, as the control plane persisted it. */
export interface CanonicalSecurityFinding {
  control:
    | "firewall.default_inbound"
    | "ssh.password_authentication"
    | "ssh.root_login"
    | "ssh.port"
    | "bruteforce.fail2ban"
    | "updates.unattended_upgrades"
    | "updates.pending_security"
    | "updates.reboot_required"
    | "kernel.sysctl"
    | "exposure.listeners"
    | "exposure.published_ports"
    | "tls.certificate_expiry"
    | "ssh.user_ca_trust"
    | "ssh.host_certificate";
  state: "drifted" | "unknown" | "exception";
  severity: "critical" | "high" | "medium" | "low" | "info";
  expected: string;
  observed: string;
  /** Stable follow-up code, e.g. `no_authorized_key` or `exposed_published_port`. */
  reason_code?: string;
  remediation: {
    /** `automatic` controls can be repaired through the repair route. */
    capability: "automatic" | "manual" | "none";
    action?: string;
  };
  /** Only the expiry: the exception's owner and reason are not returned. */
  exception?: { expires_at: string };
}

/**
 * Host security posture from the StackKits evidence the Guard last reported,
 * judged by the control plane at read time. Never derived from the heartbeat: a
 * connected, healthy server without fresh evidence is `unknown`, and `unknown`
 * is never compliant. Absent on a server without a Guard.
 */
export interface CanonicalServerSecurity {
  state: "compliant" | "drifted" | "unknown" | "exception_only";
  /** Why `state` is unknown (not_observed, evidence_stale, stackkit_cli_unsupported, ...). */
  reason_code?: string;
  baseline_version?: string;
  observed_at?: string;
  expires_at?: string;
  findings: CanonicalSecurityFinding[];
}

/** A snapshot's age never proves a restore works; only a verified drill speaks for that. */
export interface CanonicalServerRecovery {
  backup: {
    state: "fresh" | "stale" | "unknown";
    reason_code?: string;
    last_snapshot_at?: string;
    /** ISO 8601 duration, e.g. `PT36H`. */
    policy_max_age: string;
  };
  restore_drill: {
    state: "verified" | "stale" | "unknown";
    reason_code?: string;
    verified_at?: string;
    policy_max_age: string;
  };
}

export interface CanonicalServerUpdates {
  guard: {
    version?: string;
    /** True when the Guard's update path admits only signed releases. */
    signed: boolean;
    state:
      | "current"
      | "staged"
      | "trial"
      | "denied"
      | "rolled_back"
      | "layout_rolled_back"
      | "recovery_needed"
      | "reinstall_required"
      | "unknown";
  };
  /** Read from the security evidence; a field the evidence does not state is absent. */
  os: {
    pending_security_updates?: number;
    reboot_required?: boolean;
    last_unattended_run?: string;
  };
}

/**
 * The Guard facts persisted for the server's worker. No credential or key
 * material. `credential_generation` is the value the fenced credential rotation
 * must echo as `expected_credential_generation`. Absent on a server without a
 * Guard worker.
 */
export interface CanonicalServerCapabilities {
  identity_binding: "key_bound" | "legacy_bearer" | "unknown";
  credential_generation: number;
  guard_operations?: {
    contract: string;
    /** The journal state. */
    state?: string;
    /** True only while the journal is writable and nothing is unresolved. */
    durable: boolean;
    unresolved_outcome_unknown: number;
    unacked_results: number;
    in_flight: number;
    journal_bytes?: number;
    journal_budget_bytes?: number;
    reason?: string;
  };
  guard_posture?: {
    mode: "split" | "legacy_root" | "unavailable";
    reported: boolean;
    deny_mutations: boolean;
    update_state?: string;
    update_version?: string;
    update_reason?: string;
    binding_pin?: "present" | "absent" | "unreadable";
  };
  /** Present while mutating commands stay refused until this server is paired again. */
  binding_repair?: {
    required: boolean;
    code: string;
  };
  /**
   * The names the home on this server opens under. With an address it is used
   * only at home: the DNS server there alone knows the names.
   */
  home_names?: {
    domain: string;
    address?: string;
    sign_in_host?: string;
    ca_sha256?: string;
  };
  /** Persisted Connected evidence; see GuardRoundTripEvidence. */
  command_round_trip?: {
    state: "verified" | "stale" | "superseded" | "absent";
    reason_code?: string;
    acknowledged_at?: string;
    generation?: number;
    /** `https` (bound HTTPS hub) or `mtls` (gRPC listener). */
    transport?: "https" | "mtls";
  };
}

/** One repair of named drifted controls (`POST /api/v1/servers/{id}/security/repairs`). */
export interface SecurityRepair {
  id: string;
  server_id: string;
  mode: "operator" | "auto";
  requested_by: string;
  controls: string[];
  status:
    | "queued"
    | "dispatched"
    | "succeeded"
    | "manual_required"
    | "blocked"
    | "failed"
    | "expired"
    | "outcome_unknown";
  reason_code?: string;
  command_id: string;
  steps?: { control: string; status: string; reason_code?: string }[];
  requested_at: string;
  expires_at: string;
  dispatched_at?: string;
  finished_at?: string;
}

/** The owner's approval of automatic repair; off by default, expiring, never self-renewing. */
export interface SecurityAutoRepair {
  server_id: string;
  enabled: boolean;
  active: boolean;
  controls: string[];
  expires_at?: string;
  approved_by?: string;
  approved_at?: string;
  allowed_controls: string[];
}

/** One entry of the findings ledger (open or resolved episode). */
export interface SecurityFindingRecord {
  id: string;
  key: string;
  scope: "security" | "recovery" | "guard";
  severity: "critical" | "high" | "medium" | "low" | "info";
  state: string;
  expected: string;
  observed: string;
  reason_code?: string;
  remediation_capability?: "automatic" | "manual" | "none";
  opened_at: string;
  last_seen_at: string;
  alerted_at?: string;
  resolved_at?: string;
}

/**
 * The homelab a person installed on this server themselves. Absent when there
 * is none and when kombify installed it.
 */
export interface CanonicalServerHome {
  state: "found" | "joining" | "failed" | "joined" | "blocked";
  /** Why it cannot join, or cannot join yet. */
  reason?: string;
  folder?: string;
  name?: string;
  instance_id?: string;
  stackkit?: string;
  version?: string;
  target_version?: string;
  job_id?: string;
}

/** The folder kombify installs a homelab in. */
const KOMBIFY_HOME_FOLDER = "/opt/stackkit";

/**
 * The person's own homelab keeps this server until it joined: kombify installs
 * nothing beside it, so use cases are not offered there yet.
 */
export function heldByOwnHome(
  server: CanonicalServer | null | undefined,
): boolean {
  const home = server?.home;
  return Boolean(
    home && home.state !== "joined" && home.folder !== KOMBIFY_HOME_FOLDER,
  );
}

export interface CanonicalGuardMessage {
  id: string;
  params?: Record<string, string | number>;
}

export interface CanonicalGuardFact {
  key:
    | "bound"
    | "connected"
    | "operations"
    | "configuration"
    | "updated"
    | "recoverable"
    | "reachable";
  state: "ok" | "attention" | "unknown";
  reduced: boolean;
  observed_at?: string;
  expires_at?: string;
  reason: CanonicalGuardMessage;
  next?: CanonicalGuardMessage;
  details: CanonicalGuardMessage[];
}

/**
 * Canonical 7-fact Guard readiness verdict persisted/evaluated by the backend
 * (GUARD-RELIABILITY-SECURITY-TARGET.md §5.1). The UI renders this directly
 * without client-side state derivation.
 */
export interface CanonicalGuardReadiness {
  evaluated_at: string;
  facts: CanonicalGuardFact[];
  ok_count: number;
  attention_count: number;
  unknown_count: number;
  ready: boolean;
  overall: "ready" | "attention" | "unverified";
  notices?: CanonicalGuardMessage[];
}

export interface CanonicalServer {
  node_role?: string;
  id: string;
  node_id: string;
  kit_deployment_id?: string;
  name: string;
  worker_id?: string;
  lifecycle: CanonicalServerLifecycle;
  connection: CanonicalServerConnection;
  health: CanonicalServerHealth;
  channels: CanonicalServerChannel[];
  inventory_revision: number;
  provider: CanonicalServerProvider;
  environment_class?: "local" | "cloud" | "unknown" | string;
  offering?: "self_owned_device" | "external_vps" | "managed_vps" | string;
  provider_id?: string;
  provider_target_ref?: string;
  availability_owner?: "customer" | "provider" | string;
  operations_owner?: "customer" | "kombify" | string;
  target_evidence?: CanonicalRuntimeTargetEvidence;
  last_outcome?: ServerOutcome;
  mutations_allowed: boolean;
  /** The runtime record carries a public IPv4 another node can dial. */
  public_address_ready?: boolean;
  /**
   * Node-scoped capability contract: exactly what this server's own state
   * admits right now, each id backed by an endpoint that exists. Absent on a
   * backend that predates the capability field — treat that as "no grant"
   * rather than as "everything allowed".
   */
  allowed_actions?: string[];
  /** StackKit-deployment scope, kept separate from the node scope. */
  stack_actions?: string[];
  home?: CanonicalServerHome;
  reach?: CanonicalGuardReach;
  security?: CanonicalServerSecurity;
  recovery?: CanonicalServerRecovery;
  updates?: CanonicalServerUpdates;
  capabilities?: CanonicalServerCapabilities;
  guard_readiness?: CanonicalGuardReadiness;
  created_at: string;
  updated_at: string;
}

type CanonicalServerWire = Omit<CanonicalServer, "last_outcome"> & {
  last_outcome?: unknown;
};

function normalizeCanonicalServer(
  server: CanonicalServerWire,
): CanonicalServer {
  return {
    ...server,
    last_outcome: normalizeServerOutcome(server.last_outcome) ?? undefined,
  };
}

export type LegacyServerStateName =
  "provisioned" | "healthy" | "degraded" | "stale" | "offline";

/**
 * Client mirror of `pkg/serverregistry.LegacyServerState`.
 *
 * The canonical read model publishes connection and health as two orthogonal
 * dimensions. Views that still speak the single-valued legacy vocabulary
 * collapse them HERE, from persisted state, instead of asking a legacy route to
 * do it. The mapping is copied verbatim from the Go doc comment; changing one
 * side without the other is a contract break.
 */
function legacyServerState(
  connection: string | undefined,
  health: string | undefined,
): LegacyServerStateName {
  switch ((connection ?? "").trim().toLowerCase()) {
    case "connected":
      switch ((health ?? "").trim().toLowerCase()) {
        case "degraded":
        case "unhealthy":
          return "degraded";
        default:
          return "healthy";
      }
    case "degraded":
      return "degraded";
    case "stale":
      return "stale";
    case "offline":
    case "revoked":
      return "offline";
    default:
      return "provisioned";
  }
}

/**
 * Whether the machine itself is connected and healthy. An application that is
 * down shows on the server (`application_down`) but does not stop the machine
 * from taking a rollout, which may be the very thing that repairs it.
 */
export function serverMachineHealthy(
  server: Pick<CanonicalServer, "connection" | "health">,
): boolean {
  const health =
    server.health.reason_code === "application_down"
      ? "healthy"
      : server.health.state;
  return legacyServerState(server.connection.state, health) === "healthy";
}

/**
 * Client mirror of `pkg/serverregistry.LegacyRolloutReady`. Deliberately
 * stricter than `mutations_allowed`, which also permits a degraded connection.
 */
export function serverRolloutReady(server: CanonicalServer): boolean {
  return (
    serverMachineHealthy(server) && server.lifecycle.state.trim() === "active"
  );
}

export type RegistryServiceStatus =
  | "pending"
  | "starting"
  | "healthy"
  | "reachable"
  | "unhealthy"
  | "running"
  | "stopped"
  | "error"
  | "observed"
  | "adopting"
  | "migrating"
  | "deploying"
  | "archived"
  | "pending_verification"
  | "unknown";

export type RegistryManagementState = "managed" | "observed";

export const registryManagementStates: readonly RegistryManagementState[] = [
  "managed",
  "observed",
];

/**
 * Raised when a service projection arrives without a usable
 * `management_state`.
 *
 * `management_state` is a REQUIRED field of the canonical service read model
 * (`serviceregistry.ManagementState`, persisted since migration 073/074 and
 * emitted non-omitempty by every service response). Treating a missing or
 * unrecognized value as "not managed" would silently strip Move, Adopt, and
 * every managed-only control from a genuinely managed application, and the UI
 * would look correct while lying. The client fails loudly instead.
 */
export class ManagementStateContractError extends Error {
  readonly received: unknown;
  readonly context: string;

  constructor(context: string, received: unknown) {
    super(
      `Service ${context} is missing a usable management_state (received ${JSON.stringify(received) ?? "undefined"}). ` +
        "The canonical read model always reports 'managed' or 'observed'; " +
        "refusing to guess an ownership state.",
    );
    this.name = "ManagementStateContractError";
    this.context = context;
    this.received = received;
  }
}

/**
 * Parse a `management_state` value from an API response. Never falls back to a
 * default — an absent or unknown value is a contract violation, not an
 * "observed" service.
 */
export function parseManagementState(
  value: unknown,
  context: string,
): RegistryManagementState {
  if (typeof value !== "string") {
    throw new ManagementStateContractError(context, value);
  }
  const normalized = value.trim().toLowerCase();
  const match = registryManagementStates.find(
    (candidate) => candidate === normalized,
  );
  if (!match) {
    throw new ManagementStateContractError(context, value);
  }
  return match;
}

type RegistryServiceWire = Omit<RegistryService, "management_state"> & {
  management_state: unknown;
};

/**
 * The newest native move of this application that is still shown
 * (homelab/docs/APPLICATION-MOVE-UNWIND.md, section 10): the Placement Board
 * hydrates from it after a reload or a deploy.
 */
export interface RegistryMoveStatus {
  job_id: string;
  job_state: string;
  outcome_state?: string;
  unwind_protocol: number;
  unwind_state?: string;
  unwind_reason_code?: string;
  unwind_job_id?: string;
  unwind_job_state?: string;
  /** The owner may start the application on its source server again now. */
  can_unwind: boolean;
}

function normalizeRegistryService(
  service: RegistryServiceWire,
  context: string,
): RegistryService {
  const { management_state, ...rest } = service;
  return {
    ...rest,
    management_state: parseManagementState(management_state, context),
  };
}

export interface RegistryCatalogService {
  id: string;
  display_name: string;
  type: string;
  description: string;
  required?: boolean;
  recommended?: boolean;
  foundations: string[];
}

export interface RegistryKitDeployment {
  id: string;
  name: string;
  status: string;
  stackkit_foundation: string;
  server_mode?: string;
  runtime_lane?: string;
  runtime_offering_id?: string;
  provider_id?: string;
  /** Historical non-authoritative provider label. */
  lease_provider?: string;
  ionos_datacenter?: string;
  provider_region?: string;
  server_provisioning_mode?: string;
}

export interface RegistryServer {
  id: string;
  kit_deployment_id: string;
  name: string;
  hostname?: string;
  role: string;
  role_label: string;
  worker_id?: string;
  lease_id?: string;
  status?:
    "provisioned" | "healthy" | "degraded" | "stale" | "offline" | string;
  health_state?:
    "provisioned" | "healthy" | "degraded" | "stale" | "offline" | string;
  last_seen?: string;
  rollout_ready: boolean;
}

/** One server the native relocation API admits as destination. */
export interface RegistryMoveDestination {
  kit_deployment_id: string;
  server_id: string;
  agent_id: string;
}

export type RegistryMoveIneligibleCode =
  | "unsupported_adapter"
  | "multi_app_use_case"
  | "local_hardware_bound"
  | "insufficient_capacity"
  | "same_stack_deployment"
  | "destination_not_relocatable"
  | "server_not_ready"
  | "command_channel_unfenced"
  | "relocation_unsupported"
  | "application_has_secrets"
  | "application_not_cloud_eligible"
  // `string & {}` keeps the known literals visible while admitting codes a
  // newer backend adds; callers fall back to generic copy for those.
  // eslint-disable-next-line @typescript-eslint/no-empty-object-type
  | (string & {});

/** One server column blocked from receiving this service, with its reason. */
export interface RegistryMoveIneligibleDestination {
  kit_deployment_id?: string;
  server_id: string;
  code: RegistryMoveIneligibleCode;
  /** English backend diagnostic; the UI renders localized copy by `code`. */
  reason: string;
}

/** Non-blocking pre-flight notice surfaced before confirming an admitted move. */
export interface RegistryMoveWarning {
  code:
    | "direct_transfer_network_required"
    | "encrypted_relay_transport"
    // eslint-disable-next-line @typescript-eslint/no-empty-object-type
    | (string & {});
  /** English backend diagnostic; the UI renders localized copy by `code`. */
  message: string;
  server_id?: string;
}

/** The native move of one installed application or multi-app use case, as the backend admits it. */
export interface RegistryServiceMove {
  workload_ref: string;
  /** Present when moving this service moves its whole multi-app use case as one coherent unit. */
  use_case?: string;
  /** All member workload refs moved together when `use_case` is set. */
  use_case_workloads?: string[];
  /** Human-readable member application names moved together when `use_case` is set. */
  use_case_service_names?: string[];
  source_agent_id: string;
  destinations: RegistryMoveDestination[];
  ineligible_destinations?: RegistryMoveIneligibleDestination[];
  warnings?: RegistryMoveWarning[];
}

export interface RegistryService {
  id?: string;
  name: string;
  display_name: string;
  application_key?: string;
  application_name?: string;
  type: string;
  status: RegistryServiceStatus;
  health_state?:
    "starting" | "healthy" | "reachable" | "unhealthy" | "unknown" | string;
  observed_at?: string;
  management_state: RegistryManagementState;
  migration_status?: string;
  placement_scope?: "stack";
  /** Present only when this one application can be moved now. */
  move?: RegistryServiceMove;
  /** The application's shown native move, if one is. */
  move_status?: RegistryMoveStatus;
  kit_deployment_id: string;
  stack_name: string;
  server_id: string;
  server_name: string;
  port?: number;
  url?: string;
}

export interface ServiceRegistryPayload {
  catalog: RegistryCatalogService[];
  kit_deployments: RegistryKitDeployment[];
  servers: RegistryServer[];
  services: RegistryService[];
}

type ServiceRegistryWirePayload = Omit<ServiceRegistryPayload, "services"> & {
  services: RegistryServiceWire[];
};

/** List canonical Nodes, optionally scoped to one StackKit deployment. */
export async function listCanonicalServers(
  kitDeploymentId?: string,
): Promise<CanonicalServer[]> {
  const query = kitDeploymentId
    ? `?kit_deployment_id=${encodeURIComponent(kitDeploymentId)}`
    : "";
  const res = await fetchApi<CanonicalServerWire[]>(`/api/v1/servers${query}`);
  return (res.data ?? []).map(normalizeCanonicalServer);
}

/** Current dashboard inventory excludes terminal aggregates but keeps their direct audit route. */
export function isCurrentCanonicalServer(server: CanonicalServer): boolean {
  return server.lifecycle.state.trim().toLowerCase() !== "decommissioned";
}

/** Read one canonical server aggregate. */
export async function getCanonicalServer(
  serverId: string,
): Promise<CanonicalServer> {
  const res = await fetchApi<CanonicalServerWire>(
    `/api/v1/servers/${encodeURIComponent(serverId)}`,
  );
  return normalizeCanonicalServer(res.data);
}

export interface SelfOwnedServerDetachReceipt {
  server_id: string;
  agent_id: string;
  revision: number;
  generation: number;
  detached_at: string;
  replay: boolean;
}

/** Add the homelab this server reports to the signed-in owner's account. */
export async function confirmServerHome(
  serverId: string,
  home: CanonicalServerHome,
): Promise<CanonicalServerHome> {
  const res = await fetchApi<{ home: CanonicalServerHome }>(
    `/api/v1/servers/${encodeURIComponent(serverId)}/home`,
    {
      method: "POST",
      body: JSON.stringify({
        folder: home.folder ?? "",
        instance_id: home.instance_id ?? "",
      }),
    },
  );
  return res.data.home;
}

/** Revoke one exact BYO Agent and retain its terminal canonical server receipt. */
export async function detachSelfOwnedServer(
  serverId: string,
): Promise<SelfOwnedServerDetachReceipt> {
  const res = await fetchApi<SelfOwnedServerDetachReceipt>(
    `/api/v1/servers/${encodeURIComponent(serverId)}/detach`,
    {
      method: "POST",
      body: JSON.stringify({ confirm_server_id: serverId }),
    },
  );
  return res.data;
}

export async function listServiceRegistry(): Promise<ServiceRegistryPayload> {
  const res = await fetchApi<ServiceRegistryWirePayload>(
    "/api/v1/registry/services",
  );
  const { services, ...payload } = res.data;
  return {
    ...payload,
    services: (services ?? []).map((service, index) =>
      normalizeRegistryService(service, `services[${index}]`),
    ),
  };
}

export async function deleteRegistryService(
  serviceId: string,
): Promise<{ message: string; id: string }> {
  const res = await fetchApi<{ message: string; id: string }>(
    `/api/v1/registry/services/${serviceId}`,
    {
      method: "DELETE",
    },
  );
  return res.data;
}
