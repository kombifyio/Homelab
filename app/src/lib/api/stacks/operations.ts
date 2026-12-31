import {
  normalizeServerOutcome,
  type ServerOutcome,
} from "#lib/support/server-outcome.js";
import type { RegistryManagementState } from "../registry";
import type { ServiceCatalogRef } from "../services";
import { apiRequest } from "./helpers";
import type {
  KitDeployment,
  PrivilegedRouteDecision,
  SavedSetupDecision,
} from "./types";

export interface StackMetricValue {
  status: "ok" | "unknown" | "error" | string;
  value?: number;
  unit?: string;
}

export interface StackServerHealth {
  state: "healthy" | "stale" | "offline" | "pending" | "unknown" | string;
  source: string;
  cpu_percent: StackMetricValue;
  memory_percent: StackMetricValue;
  disk_percent: StackMetricValue;
  uptime_seconds: StackMetricValue;
  updated_at?: string;
  notes?: string[];
}

export interface StackServerAddress {
  address: string;
  scope: string;
  provenance: string;
}

export interface StackServerEndpoint {
  service_id?: string;
  service_key?: string;
  name?: string;
  url: string;
  domain?: string;
  visibility?: string;
  health?: string;
  provenance?: string;
  source: string;
  observed_at?: string;
}

export interface StackServerStackKit {
  name?: string;
  catalog_ref?: string;
  version?: string;
  mode?: string;
  context?: string;
  paas?: string;
  compute_tier?: string;
  state: string;
  sources: string[];
}

export interface StackOperationServer {
  id: string;
  /** Canonical server id when `id` is the agent's worker id. */
  server_id?: string;
  hostname: string;
  role: string;
  status: string;
  assignment: "stack" | "unassigned" | string;
  kit_deployment_id?: string;
  agent_id: string;
  ip?: string;
  host_addresses?: StackServerAddress[];
  os?: string;
  os_version?: string;
  arch?: string;
  domains?: string[];
  service_endpoints?: StackServerEndpoint[];
  stackkit?: StackServerStackKit;
  last_seen?: string;
  approved: boolean;
  approved_at?: string;
  precheck_state: string;
  source?: "worker-registry" | "managed-runtime" | string;
  lease_id?: string;
  runtime_lane?: string;
  runtime_offering_id?: string;
  desired_state?: string;
  enrollment_status?: string;
  assignable?: boolean;
  last_outcome?: ServerOutcome;
  capabilities: {
    cpu_cores?: number;
    ram_mb?: number;
    disk_gb?: number;
    gpu?: string;
    has_nvme?: boolean;
    has_hw_transcode?: boolean;
    docker_version?: string;
    // Agent identity and the two provenance halves of the service model. They
    // are what lets the dashboard explain an empty service list instead of
    // only reporting it.
    agent_version?: string;
    stackkit_manifest_observed?: boolean;
    service_discovery_observed?: boolean;
    provider?: string;
    lifecycle_state?: string;
    connection_state?: string;
    health_state?: string;
    runtime_slot_key?: string;
    runtime_slot_id?: string;
    runtime_slot_generation?: string;
    stackkit?: string;
    tags?: string;
    tenant_id?: string;
    runtime_lane?: string;
    runtime_offering_id?: string;
    lease_id?: string;
    desired_state?: string;
    enrollment_status?: string;
    runtime_ssh_host?: string;
    runtime_ssh_user?: string;
    runtime_ssh_port?: number;
    region?: string;
    image?: string;
    // These fields are emitted by the backend authority-aware inventory.
    // They are the only basis for exposing stale-custody resolution in the
    // server Settings view.
    execution_authority?: string;
    authority_state?: string;
  };
  health: StackServerHealth;
}

export type StackOperationServerWire = Omit<
  StackOperationServer,
  "last_outcome"
> & {
  last_outcome?: unknown;
};

export function normalizeStackOperationServer(
  server: StackOperationServerWire,
): StackOperationServer {
  return {
    ...server,
    last_outcome: normalizeServerOutcome(server.last_outcome) ?? undefined,
  };
}

type StackOperationsPayloadWire = Omit<
  StackOperationsPayload,
  "stack" | "servers" | "retiredServers"
> & {
  stack: KitDeployment;
  servers: StackOperationServerWire[];
  retiredServers?: StackOperationServerWire[];
};

type StackServerDetailsPayloadWire = Omit<
  StackServerDetailsPayload,
  "stack" | "server"
> & {
  stack: KitDeployment;
  server: StackOperationServerWire;
};

export interface StackOperationService {
  id?: string;
  management_state?: RegistryManagementState;
  catalog?: Pick<ServiceCatalogRef, "id" | "logo">;
  name: string;
  display_name: string;
  type: string;
  status: string;
  url?: string;
  port?: number;
  target_server?: string;
  target_server_id?: string;
  desired_state?: string;
  observed_state?: string;
  access?: {
    mode: "direct" | "relay" | "unavailable" | string;
    url?: string;
    access_profile_ref?: string;
    reason_code?: string;
    route_id?: string;
  };
  allowed_actions?: Array<"start" | "stop" | "restart" | string>;
  /** A unit of the server's operating system, no app of the homelab. */
  host_unit?: boolean;
}

export interface StackReadiness {
  status: string;
  can_start: boolean;
  required_servers: number;
  approved_servers: number;
  connected_servers: number;
  pending_servers: number;
  assigned_servers: number;
  available_servers: number;
  unassigned_servers: number;
  message: string;
  review_required: boolean;
}

export interface StackNextStep {
  id: string;
  label: string;
  description: string;
  status: "completed" | "current" | "pending" | string;
  action?: string;
}

export interface StackOperationKPIs {
  registered_servers: number;
  healthy_servers: number;
  running_services: number;
  active_alerts: number;
}

export interface StackOperationMonitoring {
  status: string;
  queryBackend: string;
  queryBackendStatus?: string;
  ingestBackend: string;
  ingestStatus?: string;
  otlpStatus?: string;
  collectorMode: string;
  compatibilityMode: string;
  seriesCount?: number;
  unscopedAlerts?: number;
  alertRuleCount?: number;
  queryProof?: string;
  rangeProof?: string;
  message?: string;
}

export interface StackOperationAlert {
  name: string;
  severity: string;
  message: string;
  value: number;
  status: string;
  labels?: Record<string, string>;
}

export interface StackLatestFailure {
  job_id: string;
  type: string;
  state: string;
  step?: string;
  message?: string;
  error?: string;
  reason?: string;
  /** The one server the failed job ran on. */
  server_id?: string;
  signature_id?: string;
  playbook_ref?: string;
  /** The agent on that server the job dispatched to. */
  agent_id?: string;
  lease_id?: string;
  runtime_ip?: string;
  runtime_phase?: string;
  target_bootstrap?: Record<string, unknown>;
  runtime_diagnostics?: Record<string, unknown>;
  diagnostics_available: boolean;
  created_at?: string;
  updated_at?: string;
}

export interface StackRuntimeLifecyclePhase {
  id: string;
  status: "pending" | "running" | "completed" | "failed" | string;
  message?: string;
  observed_at?: string;
  evidence?: Record<string, unknown>;
}

export interface StackRuntimeLifecycle {
  version: "homelab.runtime-lifecycle/v1" | string;
  current_phase?: string;
  last_safe_checkpoint?: string;
  phases: StackRuntimeLifecyclePhase[];
}

export interface StackOperationsJob {
  id: string;
  type: string;
  state: string;
  progress: number;
  step?: string;
  message?: string;
  error?: string;
  wait_reason?: string;
  next_resume_at?: string;
  resume_available_at?: string;
  resume_available?: boolean;
  /** The one server the job runs on. */
  server_id?: string;
  /** The agent on that server the job dispatches to. */
  agent_id?: string;
  /** Fallback target for rows recorded before `server_id`. */
  lease_id?: string;
  runtime_ip?: string;
  created_at?: string;
  updated_at?: string;
}

export interface StackOperationsPayload {
  stack: KitDeployment & { status?: string; state?: string };
  readiness: StackReadiness;
  nextSteps: StackNextStep[];
  kpis: StackOperationKPIs;
  servers: StackOperationServer[];
  /** Terminal managed generations excluded from current inventory and KPIs. */
  retiredServers?: StackOperationServer[];
  services: StackOperationService[];
  monitoring: StackOperationMonitoring;
  alerts: StackOperationAlert[];
  currentJob?: StackOperationsJob | null;
  runtimeLifecycle?: StackRuntimeLifecycle | null;
  latestFailure?: StackLatestFailure | null;
  custodyLeases?: StackCustodyLease[] | null;
}

/**
 * A managed-runtime lease that still holds custody but has no machine behind
 * it. It is deliberately not a server: rendering it as one produced cards for
 * VMs that had already been deleted at the provider.
 */
export interface StackCustodyLease {
  lease_id: string;
  server_id?: string;
  label: string;
  provider?: string;
  reason: string;
  status?: string;
  last_known_ip?: string;
  updated_at?: string;
  allowed_actions?: Array<"decommission" | "resolve_custody">;
}

export interface StackServerDetailsPayload {
  stack: KitDeployment & { status?: string; state?: string };
  server: StackOperationServer;
  services: StackOperationService[];
  checks: StackServerCheck[];
  logs: Array<Record<string, unknown>>;
  health: StackServerHealth;
  monitoring: StackOperationMonitoring;
  privileged_route_decision?: PrivilegedRouteDecision;
  saved_setup_decision?: SavedSetupDecision;
  /** The stored StackSpec v2 a change set starts from. */
  stack_spec?: Record<string, unknown>;
}

export interface StackServerCheck {
  id: string;
  worker_id: string;
  kit_deployment_id?: string;
  check_type: string;
  description?: string;
  blocking: boolean;
  status: string;
  message?: string;
  details?: Record<string, unknown>;
  error?: string;
  executed_at?: string;
  duration_ms?: number;
  request_id?: string;
}

export interface AssignStackWorkerResponse {
  kit_deployment_id: string;
  worker_id: string;
  server: StackOperationServer;
}

type AssignStackWorkerResponseWire = Omit<
  AssignStackWorkerResponse,
  "server"
> & { server: StackOperationServerWire };

export async function getStackOperations(
  stackId: string,
): Promise<StackOperationsPayload> {
  const encoded = encodeURIComponent(stackId);
  const payload = await apiRequest<StackOperationsPayloadWire>(
    "GET",
    `/api/v1/stacks/${encoded}/operations`,
  );
  return {
    ...payload,
    servers: payload.servers.map(normalizeStackOperationServer),
    retiredServers: payload.retiredServers?.map(normalizeStackOperationServer),
  };
}

export async function getStackServerDetails(
  stackId: string,
  serverId: string,
): Promise<StackServerDetailsPayload> {
  const payload = await apiRequest<StackServerDetailsPayloadWire>(
    "GET",
    `/api/v1/stacks/${encodeURIComponent(stackId)}/servers/${encodeURIComponent(
      serverId,
    )}`,
  );
  return {
    ...payload,
    server: normalizeStackOperationServer(payload.server),
  };
}

export async function assignStackWorker(
  stackId: string,
  workerId: string,
): Promise<AssignStackWorkerResponse> {
  const payload = await apiRequest<AssignStackWorkerResponseWire>(
    "POST",
    `/api/v1/stacks/${encodeURIComponent(stackId)}/workers/${encodeURIComponent(
      workerId,
    )}/assign`,
  );
  const { server, ...result } = payload;
  return {
    ...result,
    server: normalizeStackOperationServer(server),
  };
}
