// Servers, the deployment and the homelab.
import type { HomelabView } from "../../src/lib/api/homelab.js";
import type { CanonicalServer } from "../../src/lib/api/registry.js";
import type {
  KitDeployment,
  StackOperationServer,
} from "../../src/lib/api/stacks.js";
import { AT, SERVERS, STACK } from "../move-look.js";
import { APPLICATIONS } from "./applications.js";
import {
  CLOUD,
  DAY,
  HOME,
  HOUR,
  MINUTE,
  ago,
  type ServerId,
} from "./shared.js";

// ---------------------------------------------------------------------------
// Servers and the deployment
// ---------------------------------------------------------------------------

const FACTS = {
  [HOME]: {
    ip: "192.168.178.20",
    cpu: 31,
    memory: 44,
    disk: 58,
    ramMb: 16384,
    diskGb: 1000,
    cores: 8,
    environment: "local" as const,
    region: undefined,
  },
  [CLOUD]: {
    ip: "203.0.113.20",
    cpu: 18,
    memory: 52,
    disk: 36,
    ramMb: 8192,
    diskGb: 160,
    cores: 4,
    environment: "cloud" as const,
    region: "eu-central",
  },
};

const metric = (value: number) => ({
  status: "ok" as const,
  value,
  unit: "percent",
});

/** The product's rule: a server with an application that is down is not healthy. */
export const shownHealth = (id: ServerId) =>
  APPLICATIONS.homeassistant!.server === id ? "degraded" : "healthy";

export function canonicalServer(id: ServerId): CanonicalServer {
  const facts = FACTS[id];
  return {
    id,
    node_id: id,
    kit_deployment_id: STACK,
    node_role: SERVERS[id].role,
    name: SERVERS[id].name,
    worker_id: SERVERS[id].agent,
    lifecycle: { state: "active", desired_state: "active" },
    connection: {
      state: "connected",
      changed_at: AT,
      last_heartbeat_at: ago(MINUTE),
    },
    health: {
      state: shownHealth(id),
      observed_at: ago(MINUTE),
      ...(shownHealth(id) === "degraded"
        ? { reason_code: "application_down" }
        : {}),
    },
    channels: [],
    inventory_revision: 1,
    provider: {},
    environment_class: facts.environment,
    offering:
      facts.environment === "local" ? "self_owned_device" : "external_vps",
    target_evidence: { freshness: { state: "unknown" } },
    mutations_allowed: true,
    public_address_ready: facts.environment === "cloud",
    allowed_actions: ["connect"],
    stack_actions: ["backup_status"],
    // The home is used only at home, and this device was not set up for it.
    ...(id === HOME
      ? {
          capabilities: {
            home_names: {
              domain: "lab.home",
              address: facts.ip,
              sign_in_host: "h0123456789abcdef01234567.kombifyid.com",
              ca_sha256: "5a".repeat(32),
            },
          } as CanonicalServer["capabilities"],
        }
      : {}),
    created_at: AT,
    updated_at: AT,
  };
}

export function operationServer(id: ServerId): StackOperationServer {
  const facts = FACTS[id];
  return {
    id,
    server_id: id,
    hostname: id,
    role: SERVERS[id].role,
    status: "healthy",
    assignment: "stack",
    kit_deployment_id: STACK,
    agent_id: SERVERS[id].agent,
    ip: facts.ip,
    os: "Ubuntu",
    os_version: "26.04",
    arch: "amd64",
    stackkit: {
      name: "Modern Homelab",
      catalog_ref: "modern-homelab",
      mode: "advanced",
      state: "applied",
      sources: ["manifest"],
    },
    last_seen: ago(MINUTE),
    approved: true,
    approved_at: AT,
    precheck_state: "passed",
    source: "worker-registry",
    capabilities: {
      cpu_cores: facts.cores,
      ram_mb: facts.ramMb,
      disk_gb: facts.diskGb,
      docker_version: "28.0.4",
      agent_version: "0.9.0",
      stackkit_manifest_observed: true,
      service_discovery_observed: true,
      ...(facts.region ? { region: facts.region } : {}),
    },
    health: {
      state: shownHealth(id),
      source: "agent",
      cpu_percent: metric(facts.cpu),
      memory_percent: metric(facts.memory),
      disk_percent: metric(facts.disk),
      uptime_seconds: { status: "ok", value: 9 * DAY, unit: "seconds" },
      updated_at: ago(MINUTE),
    },
  };
}

export function kitDeployment(): KitDeployment {
  return {
    id: STACK,
    kit_deployment_id: STACK,
    homelab_id: "look-homelab",
    stackkit_id: "modern-homelab",
    name: "Home",
    provider: "self-hosted",
    state: "running",
    status: "running",
    home_runs: true,
    services: Object.keys(APPLICATIONS),
    desired_workloads: Object.keys(APPLICATIONS).map((id) => ({ id })),
    server_mode: "multi",
    server_provisioning_mode: "self-owned",
    created_at: AT,
    updated_at: AT,
  };
}

export function homelabView(): HomelabView {
  return {
    homelab: {
      id: "look-homelab",
      name: "Alex and Sam's homelab",
      named: true,
      intent: {},
      created: AT,
      updated: AT,
      identity_authority: {
        state: "current",
        server_id: HOME,
        kit_deployment_id: STACK,
        identity_origin: {
          name: "home",
          host: "id.home.example.com",
          source: "own-domain",
          certificates: "publicly-trusted",
        },
        observed_at: ago(HOUR),
      },
    },
    kit_deployments: [kitDeployment()],
  };
}
