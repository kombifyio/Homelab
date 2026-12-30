import {
  outcomeFromLatestFailure,
  type ServerOutcome,
} from "#lib/support/server-outcome.js";
import { isProviderDeletionPending } from "#lib/wizard/provider-errors.js";
import { retryDispatchForFailure } from "../actions.js";
import {
  resolveFailureServer,
  resolveHomepageReadinessText,
  resolveLatestFailureSummary,
} from "../messages.js";
import type { DashboardOperations, StackDashboardItem } from "../types.js";
import type { DashboardPresentationHost } from "./host.js";

// Structured guidance for the operations surface: prefer the already-plumbed
// per-stack failure the backend surfaces; otherwise a degraded "not yet
// available" state. Both render through GuidancePanel with a retry action.
export function latestFailureDeploymentValue(
  operations: DashboardOperations | null,
  deployments: readonly StackDashboardItem[],
): StackDashboardItem | null {
  const failure = operations?.latestFailure;
  if (!failure) return null;
  return (
    deployments.find(
      (deployment) => deployment.id === failure.kit_deployment_id,
    ) ?? null
  );
}

export function latestFailureOutcomeValue(
  operations: DashboardOperations | null,
  latestFailureDeployment: StackDashboardItem | null,
): ServerOutcome | null {
  return operations?.latestFailure
    ? outcomeFromLatestFailure(operations.latestFailure, {
        serverProvisioningMode:
          latestFailureDeployment?.server_provisioning_mode,
        connectedServers: operations?.readiness?.connected_servers,
      })
    : null;
}

// A failed rollout that can restart on its existing server makes that restart
// the Node card's primary action: the prominent Deploy button cannot work
// there (the backend never reports can_start for a stack in error). Offered
// only on fresh evidence and while no job runs, from the same authority that
// decides whether the failure callout shows its restart step.
export function failureRetryLabelValue(
  host: Pick<
    DashboardPresentationHost,
    | "operations"
    | "operationsEvidenceFresh"
    | "showRuntimeProgress"
    | "deployments"
    | "latestFailureOutcome"
  >,
): string | null {
  const failure = host.operations?.latestFailure;
  if (!failure || !host.operationsEvidenceFresh || host.showRuntimeProgress) {
    return null;
  }
  if (retryDispatchForFailure(failure, host.deployments) === null) {
    return null;
  }
  return (
    host.latestFailureOutcome?.userGuidance?.nextSteps.find(
      (step) => step.kind === "retry",
    )?.label ?? null
  );
}

// Destroy/decommission history is not the default dashboard state. Keep the
// panel only while cleanup is still possible (matching custody) or the
// fleet is empty of Nodes and still holding leases.
export function showLatestFailurePanelValue(
  host: Pick<
    DashboardPresentationHost,
    | "operations"
    | "latestFailureOutcome"
    | "failedCleanupAction"
    | "dashboardServers"
    | "canonicalOnlyServers"
    | "custodyLeases"
  >,
): boolean {
  const failure = host.operations?.latestFailure;
  if (!failure || !host.latestFailureOutcome) return false;
  const type = (failure.type || "").trim().toLowerCase();
  if (type !== "destroy" && type !== "decommission") {
    return true;
  }
  if (host.failedCleanupAction) return true;
  const liveNodes =
    host.dashboardServers.length + host.canonicalOnlyServers.length;
  return liveNodes === 0 && host.custodyLeases.length > 0;
}

export function failureServerValue(
  host: Pick<
    DashboardPresentationHost,
    | "showLatestFailurePanel"
    | "latestFailureOutcome"
    | "operations"
    | "dashboardServers"
  >,
) {
  return resolveFailureServer({
    showLatestFailurePanel: host.showLatestFailurePanel,
    latestFailureOutcome: host.latestFailureOutcome,
    latestFailure: host.operations?.latestFailure,
    dashboardServers: host.dashboardServers,
  });
}

// Last-operation failures belong in job history and on the Node/service
// cards that actually failed. The homepage must not keep a degraded badge
// after the failure panel is hidden (stale destroy still leaves stack
// readiness as error/degraded).
export function showHomepageReadinessLineValue(
  operations: DashboardOperations | null,
  showLatestFailurePanel: boolean,
): boolean {
  if (!operations?.readiness || showLatestFailurePanel) {
    return false;
  }
  if (operations.latestFailure) return false;
  const status = (operations.readiness.status || "").trim().toLowerCase();
  return !["error", "failed", "degraded"].includes(status);
}

export function homepageReadinessTextValue(
  host: Pick<
    DashboardPresentationHost,
    "operations" | "dashboardConnectedServerCount"
  >,
) {
  return resolveHomepageReadinessText({
    readinessStatus: host.operations?.readiness?.status,
    canStart: host.operations?.readiness?.can_start,
    dashboardConnectedServerCount: host.dashboardConnectedServerCount,
  });
}

// Homelab sends this deletion again by itself, so the owner gets no button.
export function deletionRetriesByItselfValue(
  operations: DashboardOperations | null,
): boolean {
  return isProviderDeletionPending(
    `${operations?.latestFailure?.message ?? ""} ${operations?.latestFailure?.error ?? ""}`,
  );
}

export function latestFailureSummaryValue(
  host: Pick<
    DashboardPresentationHost,
    | "operations"
    | "latestFailureOutcome"
    | "latestFailureDeployment"
    | "deletionRetriesByItself"
  >,
): string {
  return resolveLatestFailureSummary({
    failure: host.operations?.latestFailure,
    latestFailureOutcome: host.latestFailureOutcome,
    latestFailureDeployment: host.latestFailureDeployment,
    connectedServers: host.operations?.readiness?.connected_servers,
    deletionRetriesByItself: host.deletionRetriesByItself,
  });
}
