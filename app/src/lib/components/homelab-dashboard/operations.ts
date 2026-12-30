import { parseApiError } from "#lib/api/errors.js";
import type { HomelabView } from "#lib/api/homelab.js";
import type { CanonicalService } from "#lib/api/services.js";
import type {
  KitDeployment,
  MonthlyRuntimeStatus,
  StackOperationServer,
  StackOperationsPayload,
} from "#lib/api/stacks.js";
import { tr } from "#lib/i18n.svelte.js";
import { isManagedRuntimeServer } from "#lib/managed-runtime-server.js";
import { statusLabel, type DashboardServer } from "#lib/server-card-adapter.js";
import { serverDetailHref } from "#lib/server-links.js";
import type { ViewContextDetails } from "#lib/view-context.js";
import type {
  DashboardOperations,
  ReconnectOutcome,
  StackDashboardItem,
} from "./types.js";

export const CACHE_HOMELAB = "stacks:homelab";
export const CACHE_OPERATIONS = "stacks:operations";

export function withTimeout<T>(
  promise: Promise<T>,
  ms: number,
  label: string,
): Promise<T> {
  let timeout: ReturnType<typeof setTimeout> | null = null;
  const timeoutPromise = new Promise<T>((_, reject) => {
    timeout = setTimeout(() => {
      reject(new Error(`${label} timed out after ${ms}ms`));
    }, ms);
  });

  return Promise.race([promise, timeoutPromise]).finally(() => {
    if (timeout) clearTimeout(timeout);
  });
}

export function normalizeStackDashboardItem(
  item: KitDeployment,
): StackDashboardItem {
  const raw = item as KitDeployment & {
    status?: string;
    created?: string;
    updated?: string;
  };

  return {
    ...item,
    state: item.state || raw.status || "pending",
    services: Array.isArray(item.services) ? item.services : [],
    nodes: 0,
    servicesCount: Array.isArray(item.services) ? item.services.length : 0,
    created_at: item.created_at || raw.created || "",
    updated_at: item.updated_at || raw.updated || "",
    created: raw.created || item.created_at || "",
    updated: raw.updated || item.updated_at || "",
  };
}

// Callers pass fields straight off the wire, so an absent status has to be
// an "unknown" rather than a thrown TypeError: trimming before filtering
// meant one missing field aborted the whole operations aggregate and took
// the dashboard down with an opaque "reading 'trim'". `uniqueMessages`
// below already guards the same way.
export function aggregateStatus(
  values: Array<string | undefined | null>,
): string {
  const normalized = values
    .map((value) => value?.trim().toLowerCase())
    .filter(Boolean) as string[];
  if (normalized.length === 0) return "unknown";
  if (
    normalized.some((value) =>
      ["failed", "error", "offline", "degraded", "unhealthy"].includes(value),
    )
  ) {
    return "degraded";
  }
  return normalized[0] ?? "unknown";
}

export function uniqueMessages(values: Array<string | undefined>): string {
  return Array.from(
    new Set(values.map((value) => value?.trim()).filter(Boolean)),
  ).join(" · ");
}

export function homelabStackProjection(
  currentDeployments: StackDashboardItem[],
  homelab: HomelabView | null,
  homelabName: string | null | undefined,
): Omit<StackDashboardItem, "kit_deployment_id"> {
  const created = currentDeployments
    .map((deployment) => deployment.created_at)
    .filter(Boolean)
    .sort()[0];
  const updated = currentDeployments
    .map((deployment) => deployment.updated_at)
    .filter(Boolean)
    .sort()
    .at(-1);
  return {
    id: homelab?.homelab?.id || "homelab",
    name: homelabName || tr("ui.homelabDashboardPage.yourHomelab"),
    provider: "homelab",
    state: aggregateStatus(currentDeployments.map((item) => item.state)),
    services: Array.from(
      new Set(currentDeployments.flatMap((item) => item.services)),
    ),
    created_at: created || "",
    updated_at: updated || "",
    nodes: 0,
    servicesCount: currentDeployments.reduce(
      (count, item) => count + item.servicesCount,
      0,
    ),
    created,
    updated,
  };
}

export function activeJobAcross(
  snapshots: Array<{
    deployment: StackDashboardItem;
    payload: StackOperationsPayload;
  }>,
): DashboardOperations["currentJob"] {
  if (snapshots.length === 1) {
    const job = snapshots[0]!.payload.currentJob;
    return job
      ? { ...job, kit_deployment_id: snapshots[0]!.deployment.id }
      : null;
  }
  for (const { deployment, payload } of snapshots) {
    const job = payload.currentJob;
    if (job && ["pending", "running"].includes(job.state)) {
      return { ...job, kit_deployment_id: deployment.id };
    }
  }
  return null;
}

export function aggregateOperations(
  snapshots: Array<{
    deployment: StackDashboardItem;
    payload: StackOperationsPayload;
  }>,
  currentDeployments: StackDashboardItem[],
  homelab: HomelabView | null,
  homelabName: string | null | undefined,
): DashboardOperations {
  const seenUnassigned = new Set<string>();
  const servers = snapshots.flatMap(({ deployment, payload }) =>
    payload.servers
      .filter((server) => {
        if (server.assignment !== "unassigned") return true;
        if (seenUnassigned.has(server.id)) return false;
        seenUnassigned.add(server.id);
        return true;
      })
      .map((server) => ({
        ...server,
        kit_deployment_id: server.assignment === "stack" ? deployment.id : "",
      })),
  );
  const services = snapshots.flatMap(({ payload }) => payload.services);
  const failures = snapshots
    .flatMap(({ deployment, payload }) =>
      payload.latestFailure
        ? [
            {
              ...payload.latestFailure,
              kit_deployment_id: deployment.id,
              kit_deployment_name: deployment.name,
            },
          ]
        : [],
    )
    .sort((left, right) =>
      (right.updated_at || right.created_at || "").localeCompare(
        left.updated_at || left.created_at || "",
      ),
    );
  const custodyLeases = snapshots.flatMap(
    ({ payload }) => payload.custodyLeases ?? [],
  );
  const readinessValues = snapshots.map(({ payload }) => payload.readiness);
  const firstMonitoring = snapshots[0]!.payload.monitoring;
  return {
    stack: homelabStackProjection(currentDeployments, homelab, homelabName),
    readiness: {
      status: aggregateStatus(readinessValues.map((value) => value.status)),
      can_start:
        snapshots.length === 1 && readinessValues[0]?.can_start === true,
      required_servers: readinessValues.reduce(
        (total, value) => total + value.required_servers,
        0,
      ),
      approved_servers: readinessValues.reduce(
        (total, value) => total + value.approved_servers,
        0,
      ),
      connected_servers: readinessValues.reduce(
        (total, value) => total + value.connected_servers,
        0,
      ),
      pending_servers: readinessValues.reduce(
        (total, value) => total + value.pending_servers,
        0,
      ),
      assigned_servers: readinessValues.reduce(
        (total, value) => total + value.assigned_servers,
        0,
      ),
      available_servers: readinessValues.reduce(
        (total, value) => total + value.available_servers,
        0,
      ),
      unassigned_servers: readinessValues.reduce(
        (total, value) => total + value.unassigned_servers,
        0,
      ),
      message: uniqueMessages(readinessValues.map((value) => value.message)),
      review_required:
        snapshots.length === 1 && readinessValues[0]?.review_required === true,
    },
    nextSteps: snapshots.flatMap(({ deployment, payload }) =>
      payload.nextSteps.map((step) => ({
        ...step,
        id: `${deployment.id}:${step.id}`,
      })),
    ),
    kpis: {
      registered_servers: snapshots.reduce(
        (total, { payload }) => total + payload.kpis.registered_servers,
        0,
      ),
      healthy_servers: snapshots.reduce(
        (total, { payload }) => total + payload.kpis.healthy_servers,
        0,
      ),
      running_services: snapshots.reduce(
        (total, { payload }) => total + payload.kpis.running_services,
        0,
      ),
      active_alerts: snapshots.reduce(
        (total, { payload }) => total + payload.kpis.active_alerts,
        0,
      ),
    },
    servers,
    services,
    monitoring: {
      ...firstMonitoring,
      status: aggregateStatus(
        snapshots.map(({ payload }) => payload.monitoring.status),
      ),
      message: uniqueMessages(
        snapshots.map(({ payload }) => payload.monitoring.message),
      ),
    },
    alerts: snapshots.flatMap(({ payload }) => payload.alerts),
    // Each rollout runs on one Node, so with several deployments the one
    // active job is still attributable: it carries its deployment along.
    currentJob: activeJobAcross(snapshots),
    runtimeLifecycle:
      snapshots.length === 1 ? snapshots[0]!.payload.runtimeLifecycle : null,
    latestFailure: failures[0] ?? null,
    custodyLeases,
  };
}

export function isManagedDeployment(deployment: StackDashboardItem): boolean {
  return (
    deployment.server_provisioning_mode === "kombify-cloud" ||
    deployment.server_mode === "monthly-runtime" ||
    deployment.runtime_lane === "monthly-runtime" ||
    Boolean(deployment.lease_id)
  );
}

export function hasManagedRuntimeLease(
  item: StackDashboardItem | null,
): boolean {
  if (!item) return false;
  return (
    item.server_provisioning_mode === "kombify-cloud" ||
    item.server_mode === "monthly-runtime" ||
    item.runtime_lane === "monthly-runtime" ||
    Boolean(item.lease_id?.trim())
  );
}

export function managedRuntimeProviderLabel(item: StackDashboardItem): string {
  return (
    item.provider_id ||
    item.lease_provider ||
    item.simulate_provider_id ||
    item.provider ||
    tr("ui.homelabDashboardPage.managedRuntime")
  );
}

export function isDashboardServer(server: StackOperationServer): boolean {
  if (isManagedRuntimeServer(server)) return true;
  if (!server.approved) return false;
  if (server.assignment === "stack") return true;
  return server.assignment === "unassigned" && server.assignable !== false;
}

export function isSameServer(
  left: DashboardServer | null,
  right: DashboardServer,
): boolean {
  return Boolean(
    left &&
    left.id === right.id &&
    left.kit_deployment_id === right.kit_deployment_id,
  );
}

export function canReconnectManagedRuntime(
  server: StackOperationServer,
): boolean {
  if (!server.lease_id || !isManagedRuntimeServer(server)) return false;
  return ["stalled", "pending", "stale", "offline", "error"].includes(
    server.health.state,
  );
}

export function isTenantContextDenial(reason: unknown): boolean {
  const parsed = parseApiError(reason);
  if (!parsed.isForbidden) return false;
  const details = parsed.details as
    | { error_code?: unknown; reason_code?: unknown }
    | undefined;
  return (
    details?.error_code === "tenant_context_required" ||
    details?.reason_code === "tenant_context_missing"
  );
}

export function statusKind(status: string): string {
  switch (status) {
    case "active":
    case "completed":
    case "connected":
    case "healthy":
    case "running":
    case "ok":
      return "ok";
    case "current":
    case "ready":
    case "stale":
    case "pending":
      return "warn";
    case "offline":
    case "failed":
    case "degraded":
    case "error":
      return "error";
    default:
      return "off";
  }
}

// One detail route per server, shared with the server list and Monitoring.
// Never fall back to another homelab's deployment id: a stackless server
// opens its own monitoring page instead of another homelab.
export function serverDetailsHref(
  serverId: string,
  kitDeploymentId?: string | null,
): string {
  return serverDetailHref({ serverId, deploymentId: kitDeploymentId }) ?? "#";
}

export function servicesHref(tab = "services"): string {
  return `/services?tab=${encodeURIComponent(tab)}`;
}

/**
 * Each tile links to the surface that actually reports its number: the
 * server list above for server counts, Monitoring's live section for
 * health, its alerts section for alerts, the services page for services.
 */
export function tileHref(
  tile: "servers" | "health" | "services" | "alerts",
): string {
  switch (tile) {
    case "services":
      return servicesHref("services");
    case "alerts":
      return "/monitoring#alerts";
    case "health":
      return "/monitoring#now";
    default:
      return "#dashboard-nodes-title";
  }
}

export function managedRuntimeServerHref(item: StackDashboardItem): string {
  return item.lease_id
    ? serverDetailsHref(`lease:${item.lease_id}`, item.id)
    : "#";
}

// describeReconnectResult reports what the probe actually established. It
// never claims the server is back: that claim belongs to the reloaded
// readiness projection, which is the only heartbeat evidence there is.
export function describeReconnectResult(
  leaseId: string,
  status: MonthlyRuntimeStatus,
  servers: readonly DashboardServer[],
): ReconnectOutcome {
  const server = servers.find((candidate) => candidate.lease_id === leaseId);
  const online =
    server !== undefined &&
    !["offline", "stalled", "stale", "error", "pending"].includes(
      server.health.state,
    );
  if (online) {
    return {
      leaseId,
      tone: "success",
      title: tr("ui.homelabDashboardPage.nodeIsReportingAgain"),
      body: tr("ui.homelab.probeAnswered", {
        state: statusLabel(server.health.state),
      }),
    };
  }
  const machineState =
    status.status?.state?.trim() ||
    status.observed_state?.trim() ||
    tr("ui.serverDetail.sourceNotReported");
  const enrollment =
    status.enrollment_status?.trim() || tr("ui.serverDetail.sourceNotReported");
  return {
    leaseId,
    tone: "warning",
    title: tr("ui.homelabDashboardPage.runtimeAnsweredButTheNode"),
    body: tr("ui.homelab.probeOffline", { machineState, enrollment }),
  };
}

// What kombify Cloud's Companion is told about this page while it is
// embedded: where the rollout stands and the ids of the failure or running
// job on screen. Ids and codes only. The subject is the deployment when the
// homelab has exactly one, so it is never a guess between several.
export function buildDashboardViewContext(params: {
  homelabResolved: boolean;
  homelab: HomelabView | null;
  deployments: readonly StackDashboardItem[];
  operations: DashboardOperations | null;
  showRuntimeProgress: boolean;
  showLatestFailurePanel: boolean;
  detailServiceId: string | null;
}): ViewContextDetails | null {
  if (!params.homelabResolved) return null;
  const job = params.showRuntimeProgress ? params.operations?.currentJob : null;
  const failure =
    !job && params.showLatestFailurePanel
      ? params.operations?.latestFailure
      : null;
  const facts: NonNullable<ViewContextDetails["facts"]> = {
    homelabId: params.homelab?.homelab?.id,
    serviceId: params.detailServiceId,
  };
  let state = params.deployments.length > 0 ? "ready" : undefined;
  let stackId: string | undefined;
  if (job) {
    state = "rollout_running";
    stackId = job.kit_deployment_id;
    Object.assign(facts, {
      stackId,
      jobId: job.id,
      jobType: job.type,
      serverId: job.server_id,
      leaseId: job.lease_id,
    });
  } else if (failure) {
    state = "rollout_failed";
    stackId = failure.kit_deployment_id;
    Object.assign(facts, {
      stackId,
      jobId: failure.job_id,
      jobType: failure.type,
      failedStep: failure.step,
      reasonCode: failure.reason,
      serverId: failure.server_id,
      leaseId: failure.lease_id,
    });
  }
  const deployment =
    stackId &&
    params.deployments.length === 1 &&
    params.deployments[0]!.id === stackId
      ? params.deployments[0]
      : undefined;
  return {
    state,
    subject: deployment
      ? {
          resourceType: "stackkit_deployment",
          resourceId: deployment.id,
          label: deployment.name,
        }
      : undefined,
    facts,
  };
}

/** Every component of the opened application on the same server. */
export function filterDetailMembers(
  lead: CanonicalService | null,
  canonicalServices: readonly CanonicalService[],
): CanonicalService[] {
  if (!lead) return [];
  const key = lead.application_key?.trim().toLowerCase();
  if (!key) return [lead];
  const group = canonicalServices.filter(
    (service) =>
      service.server_id === lead.server_id &&
      service.application_key?.trim().toLowerCase() === key,
  );
  return group.includes(lead) ? group : [lead, ...group];
}
