// The operations of the stack, its failures and the cockpit.
import type { StackOperationsPayload } from "../../src/lib/api/stacks.js";
import { SERVERS, STACK } from "../move-look.js";
import { kitDeployment, operationServer } from "./servers.js";
import { operationServices } from "./services.js";
import { CLOUD, HOME, HOUR, ago } from "./shared.js";

/** A managed server whose provider has not carried out the deletion yet. */
const DELETION_PENDING = {
  job_id: "job-look-deletion",
  lease_id: "lease-look",
  type: "destroy",
  state: "failed",
  error:
    "provider-control decommission attempts are exhausted: lease lease-look exhausted 4 decommission attempts within 24h0m0s without proving provider absence; last reason: provider.timeout; Homelab sends the deletion again by itself",
  diagnostics_available: false,
};

/**
 * A change of the Modern Homelab that stopped on the home server: a failed
 * deploy, no rented server (no lease), so the retry is "Restart rollout".
 */
export const STOPPED_CHANGE = {
  job_id: "job-look-stopped-change",
  kit_deployment_id: STACK,
  kit_deployment_name: "Home",
  type: "deploy",
  state: "failed",
  step: "cloud_apply",
  message:
    "StackKits rollout failed: the setup stopped responding and was ended.",
  error:
    "stackkit_apply_stalled: StackKits rollout failed before both servers had the change",
  server_id: HOME,
  agent_id: SERVERS[HOME].agent,
  retryable: true,
  diagnostics_available: false,
  created_at: ago(2 * HOUR),
  updated_at: ago(2 * HOUR),
};

/** The nightly backup finished on the server, its copy to the other place not. */
const BACKUP_COPY = {
  job_id: "job-look-backup-copy",
  kit_deployment_id: STACK,
  kit_deployment_name: "Home",
  type: "backup",
  state: "failed",
  message: "",
  reason:
    "non-retryable error (unknown): stackkit backup run failed with exit code 1: backup_offsite_copy_failed",
  error:
    "non-retryable error (unknown): stackkit backup run failed with exit code 1: backup_offsite_copy_failed",
  diagnostics_available: false,
  created_at: ago(6 * HOUR),
  updated_at: ago(6 * HOUR),
};

export function operations(
  moved: Set<string>,
  failure: "deletion" | "backup-copy" | "stopped-change" | null = null,
): StackOperationsPayload {
  const services = operationServices(moved);
  return {
    stack: { ...kitDeployment(), status: "running", state: "running" },
    readiness: {
      status: "ready",
      can_start: false,
      required_servers: 2,
      approved_servers: 2,
      connected_servers: 2,
      pending_servers: 0,
      assigned_servers: 2,
      available_servers: 0,
      unassigned_servers: 0,
      message: "",
      review_required: false,
    },
    nextSteps: [],
    kpis: {
      registered_servers: 2,
      healthy_servers: 1,
      running_services: services.filter((item) => item.status === "running")
        .length,
      active_alerts: 0,
    },
    servers: [operationServer(HOME), operationServer(CLOUD)],
    services,
    monitoring: {
      status: "ok",
      queryBackend: "tsdb",
      ingestBackend: "tsdb",
      collectorMode: "agent",
      compatibilityMode: "none",
    },
    alerts: [],
    currentJob: null,
    runtimeLifecycle: null,
    latestFailure:
      failure === "deletion"
        ? DELETION_PENDING
        : failure === "backup-copy"
          ? BACKUP_COPY
          : failure === "stopped-change"
            ? STOPPED_CHANGE
            : null,
    custodyLeases:
      failure === "deletion"
        ? [
            {
              lease_id: DELETION_PENDING.lease_id,
              label: "Kombify Cloud",
              provider: "centron",
              reason: "enrollment_failed",
              allowed_actions: ["decommission"],
            },
          ]
        : [],
  };
}

/** The API's own words while a connected server is not assigned here. */
export function withoutServer(
  payload: StackOperationsPayload,
  failures: Set<string>,
): StackOperationsPayload {
  const readiness = failures.has("server-elsewhere")
    ? {
        status: "waiting_for_server",
        message:
          "No server is currently connected. Add a local server, connect your own server or VPS, or create a Managed VPS to continue.",
      }
    : failures.has("server-unassigned")
      ? {
          status: "waiting_for_assignment",
          message: "Assign available confirmed servers before rollout.",
        }
      : {};
  return { ...payload, readiness: { ...payload.readiness, ...readiness } };
}

export function cockpit(moved: Set<string>) {
  const payload = operations(moved);
  return {
    kit_deployment_id: STACK,
    kit_deployment_count: 1,
    connected_server_count: 2,
    nextSteps: [],
    kpis: payload.kpis,
    servers: payload.servers,
    services: payload.services,
    monitoring: payload.monitoring,
    alerts: [],
    jobs: [],
  };
}
