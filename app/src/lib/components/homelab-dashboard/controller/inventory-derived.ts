import { chosenHomelabName, type HomelabView } from "#lib/api/homelab.js";
import type { CanonicalServer } from "#lib/api/registry.js";
import type { StackOperationsPayload } from "#lib/api/stacks.js";
import { serviceState, type NodeView } from "#lib/dashboard/homelab-model.js";
import { tr } from "#lib/i18n.svelte.js";
import type { DashboardServer } from "#lib/server-card-adapter.js";
import type { StackIdentity } from "#lib/stores/stackIdentity.js";
import { jobStepLabel } from "#lib/wizard/task-status.js";
import { isManagedDeployment, serverDetailsHref } from "../operations.js";
import type { DashboardOperations, StackDashboardItem } from "../types.js";
import type { DashboardInventoryHost } from "./host.js";

// The homelab's user-facing name: the saved Stack Identity is the one
// naming authority (owner direction 2026-09-26); a legacy chosen homelab
// name only fills in before an identity exists. Without either, "Your
// homelab" is the title.
export function homelabNameValue(
  identity: StackIdentity | null,
  homelab: HomelabView | null,
): string | null | undefined {
  return (
    (identity?.savedAt && identity.name?.trim()) ||
    chosenHomelabName(homelab?.homelab)
  );
}

export function currentRuntimePhaseValue(
  operations: DashboardOperations | null,
) {
  return operations?.runtimeLifecycle?.phases.find(
    (phase) => phase.id === operations?.runtimeLifecycle?.current_phase,
  );
}

// The running step in the person's language; the server's own message is
// English and technical.
export function rolloutStepValue(
  operations: DashboardOperations | null,
): string | undefined {
  return (
    jobStepLabel(operations?.runtimeLifecycle?.current_phase) ??
    jobStepLabel(operations?.currentJob?.step)
  );
}

// Only render the rollout progress card while a rollout is genuinely
// active. A failed or completed job must not leave a dead progress card
// above the server inventory.
export function showRuntimeProgressValue(
  operations: DashboardOperations | null,
  currentRuntimePhase: DashboardInventoryHost["currentRuntimePhase"],
): boolean {
  const jobState = operations?.currentJob?.state;
  if (jobState) return ["pending", "running"].includes(jobState);
  return ["pending", "running"].includes(currentRuntimePhase?.status ?? "");
}

// A failed rollout is restartable from the dashboard whatever the failed job
// type or the readiness projection says: the backend reports can_start=false
// for a managed stack in error and for failures whose type has no dedicated
// retry step (for example a pinned-release dispatch error), which left Deploy
// disabled with no way forward. Deploy starts a fresh job against the release
// pinned now; the backend still rejects it while a job is in flight. Destroy
// failures are cleanup, not rollout, and stay out.
export function failedRolloutRestartableValue(
  host: Pick<
    DashboardInventoryHost,
    "operationsEvidenceFresh" | "showRuntimeProgress" | "operations"
  >,
): boolean {
  if (!host.operationsEvidenceFresh || host.showRuntimeProgress) return false;
  const failure = host.operations?.latestFailure;
  if (!failure) return false;
  const type = (failure.type ?? "").trim().toLowerCase();
  return type !== "destroy" && type !== "decommission";
}

export function dashboardServersValue(
  host: Pick<
    DashboardInventoryHost,
    | "canonicalInventoryUnavailable"
    | "canonicalInventoryResolved"
    | "canonicalServers"
    | "operationDashboardServers"
  >,
): DashboardServer[] {
  if (host.canonicalInventoryUnavailable || !host.canonicalInventoryResolved) {
    return host.operationDashboardServers;
  }
  const ids = new Set(host.canonicalServers.map((server) => server.id));
  return host.operationDashboardServers.filter(
    (server) => ids.has(server.id) || ids.has(server.agent_id || ""),
  );
}

export function dashboardServiceCountValue(
  host: Pick<
    DashboardInventoryHost,
    | "canonicalInventoryUnavailable"
    | "canonicalInventoryResolved"
    | "canonicalServices"
    | "operations"
  >,
): number {
  return !host.canonicalInventoryUnavailable && host.canonicalInventoryResolved
    ? host.canonicalServices.length
    : (host.operations?.services.length ?? 0);
}

export function dashboardRunningServiceCountValue(
  host: Pick<
    DashboardInventoryHost,
    | "canonicalInventoryUnavailable"
    | "canonicalInventoryResolved"
    | "canonicalServices"
    | "operations"
  >,
): number {
  return !host.canonicalInventoryUnavailable && host.canonicalInventoryResolved
    ? host.canonicalServices.filter(
        (service) => serviceState(service).tone === "ok",
      ).length
    : (host.operations?.kpis.running_services ?? 0);
}

export function canonicalOnlyServersValue(
  host: Pick<
    DashboardInventoryHost,
    | "canonicalInventoryUnavailable"
    | "canonicalInventoryResolved"
    | "operationDashboardServers"
    | "canonicalServers"
    | "deploymentIds"
  >,
): CanonicalServer[] {
  if (host.canonicalInventoryUnavailable || !host.canonicalInventoryResolved) {
    return [];
  }
  const telemetryIDs = new Set(
    host.operationDashboardServers.flatMap((server) => [
      server.id,
      server.agent_id || "",
    ]),
  );
  return host.canonicalServers.filter(
    (server) =>
      !telemetryIDs.has(server.id) &&
      (!server.kit_deployment_id ||
        host.deploymentIds.has(server.kit_deployment_id)),
  );
}

export function dashboardServerCountValue(
  host: Pick<
    DashboardInventoryHost,
    "canonicalInventoryAuthoritative" | "canonicalServers" | "operations"
  >,
): number {
  return host.canonicalInventoryAuthoritative
    ? host.canonicalServers.length
    : (host.operations?.kpis.registered_servers ?? 0);
}

export function dashboardConnectedServerCountValue(
  host: Pick<
    DashboardInventoryHost,
    "canonicalInventoryAuthoritative" | "canonicalServers" | "operations"
  >,
): number {
  return host.canonicalInventoryAuthoritative
    ? host.canonicalServers.filter(
        (server) =>
          server.connection.state.trim().toLowerCase() === "connected",
      ).length
    : (host.operations?.readiness.connected_servers ?? 0);
}

export function dashboardHealthyServerCountValue(
  host: Pick<
    DashboardInventoryHost,
    "canonicalInventoryAuthoritative" | "canonicalServers" | "operations"
  >,
): number {
  return host.canonicalInventoryAuthoritative
    ? host.canonicalServers.filter(
        (server) => server.health.state.trim().toLowerCase() === "healthy",
      ).length
    : (host.operations?.kpis.healthy_servers ?? 0);
}

export function hasServerInventoryValue(
  host: Pick<
    DashboardInventoryHost,
    | "operations"
    | "dashboardServers"
    | "canonicalOnlyServers"
    | "dashboardServiceCount"
  >,
): boolean {
  return Boolean(
    host.operations &&
    (host.dashboardServers.length > 0 ||
      host.canonicalOnlyServers.length > 0 ||
      host.dashboardServiceCount > 0),
  );
}

// The homes that may need their way back: those of kombify and a Modern Homelab
// always, a home on the owner's own hardware only while no server of it is
// connected. Homelab decides whether one is lost; a link names one, and that
// one always gets an answer.
export function restorableDeploymentsValue(
  host: Pick<
    DashboardInventoryHost,
    | "canonicalInventoryAuthoritative"
    | "canonicalServers"
    | "deployments"
    | "askedRestoreId"
  >,
): StackDashboardItem[] {
  return host.deployments.filter(
    (deployment) =>
      isManagedDeployment(deployment) ||
      deployment.stackkit_id === "modern-homelab" ||
      deployment.id === host.askedRestoreId ||
      (host.canonicalInventoryAuthoritative &&
        !host.canonicalServers.some(
          (server) =>
            server.kit_deployment_id === deployment.id &&
            server.connection.state.trim().toLowerCase() === "connected",
        )),
  );
}

// While a home comes back, its restore tells the story of the rollout, its
// failure and the old server's removal. Nothing else on the page repeats it.
export function restoreCoversRolloutValue(
  host: Pick<
    DashboardInventoryHost,
    "showRuntimeProgress" | "operations" | "singleDeployment" | "restoreStates"
  >,
): boolean {
  const id =
    (host.showRuntimeProgress
      ? host.operations?.currentJob?.kit_deployment_id
      : "") ||
    host.operations?.latestFailure?.kit_deployment_id ||
    host.singleDeployment?.id;
  return Boolean(id && host.restoreStates[id] === "running");
}

// The home whose own server has checked in and still waits for its first
// rollout. Each home answers for itself, so a second home can start too.
export function reviewStartDeploymentValue(
  host: Pick<
    DashboardInventoryHost,
    | "operations"
    | "operationsEvidenceFresh"
    | "singleDeployment"
    | "deployments"
  >,
  operationsByDeployment: ReadonlyMap<string, StackOperationsPayload>,
): StackDashboardItem | null {
  if (!host.operations || !host.operationsEvidenceFresh) return null;
  if (host.singleDeployment) {
    return host.operations.readiness?.review_required &&
      host.operations.readiness.can_start === true &&
      !isManagedDeployment(host.singleDeployment)
      ? host.singleDeployment
      : null;
  }
  return (
    host.deployments.find((deployment) => {
      const readiness = operationsByDeployment.get(deployment.id)?.readiness;
      return (
        !isManagedDeployment(deployment) &&
        readiness?.review_required === true &&
        readiness.can_start === true
      );
    }) ?? null
  );
}

export function deploymentNameValue(
  deployments: readonly StackDashboardItem[],
  deploymentId: string,
): string {
  return (
    deployments.find((deployment) => deployment.id === deploymentId)?.name ||
    tr("ui.homelabDashboardPage.stackkitDeployment")
  );
}

export function nodeHrefValue(
  node: NodeView,
  deploymentIds: ReadonlySet<string>,
): string {
  if (node.server) {
    return node.server.assignment === "stack"
      ? serverDetailsHref(node.server.id, node.server.kit_deployment_id)
      : serverDetailsHref(node.nodeId);
  }
  const deploymentId =
    node.deploymentId && deploymentIds.has(node.deploymentId)
      ? node.deploymentId
      : undefined;
  return serverDetailsHref(node.nodeId, deploymentId);
}
