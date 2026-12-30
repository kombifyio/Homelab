import { page } from "$app/state";
import type { ActiveWizardRun } from "#lib/api/wizardRuns.js";
import type { NodeView } from "#lib/dashboard/homelab-model.js";
import { modernHeaderLines } from "#lib/dashboard/modern-link.js";
import type { NodeMessage } from "#lib/dashboard/node-messages.js";
import type { StatusFacts } from "#lib/dashboard/strata.js";
import type { MessageKey } from "#lib/i18n.svelte.js";
import { dashboardPreset } from "#lib/stores/dashboardPreset.svelte.js";
import type { ViewContextDetails } from "#lib/view-context.js";
import {
  buildListMessages,
  buildNodeMessages,
  buildStrataFacts,
  buildStrataQuickActions,
  buildStrataRollout,
  nodeShowsFailure as checkNodeShowsFailure,
  resolveRuntimeJobServer,
} from "../messages.js";
import { buildDashboardViewContext } from "../operations.js";
import type {
  DashboardLinkLine,
  StackDashboardItem,
  StrataRolloutSummary,
} from "../types.js";
import type { DashboardPresentationHost } from "./host.js";

export function viewContextValue(
  host: Pick<
    DashboardPresentationHost,
    | "homelabResolved"
    | "homelab"
    | "deployments"
    | "operations"
    | "showRuntimeProgress"
    | "showLatestFailurePanel"
    | "serviceSheet"
  >,
): ViewContextDetails | null {
  return buildDashboardViewContext({
    homelabResolved: host.homelabResolved,
    homelab: host.homelab,
    deployments: host.deployments,
    operations: host.operations,
    showRuntimeProgress: host.showRuntimeProgress,
    showLatestFailurePanel: host.showLatestFailurePanel,
    detailServiceId: host.serviceSheet.serviceId,
  });
}

export function runtimeJobServerValue(
  host: Pick<
    DashboardPresentationHost,
    "showRuntimeProgress" | "operations" | "deployments" | "dashboardServers"
  >,
) {
  return resolveRuntimeJobServer({
    showRuntimeProgress: host.showRuntimeProgress,
    currentJob: host.operations?.currentJob,
    deployments: host.deployments,
    dashboardServers: host.dashboardServers,
  });
}

export function strataQuickActionsValue(
  host: Pick<
    DashboardPresentationHost,
    | "deployments"
    | "homelabResolved"
    | "bannerHosted"
    | "singleDeployment"
    | "addServerHref"
  >,
) {
  return buildStrataQuickActions({
    deploymentsCount: host.deployments.length,
    homelabResolved: host.homelabResolved,
    bannerHosted: host.bannerHosted,
    singleDeployment: host.singleDeployment,
    addServerHref: host.addServerHref(),
    origin: page.url.origin,
  });
}

// The connection of each Modern Homelab between home and cloud, decided by
// the server (S7). Other kits carry no link and show nothing.
export function linkLinesValue(
  deployments: readonly StackDashboardItem[],
): DashboardLinkLine[] {
  return deployments.flatMap((deployment) =>
    modernHeaderLines(deployment.federation_link).map((line, index) => ({
      id: `${deployment.id}:${index}`,
      deploymentId: deployment.id,
      ...line,
    })),
  );
}

export function memberConfirmationOpenValue(
  deployments: readonly StackDashboardItem[],
): boolean {
  return deployments.some((deployment) =>
    ["awaiting_approval", "confirming", "installed"].includes(
      deployment.federation_link?.member?.state ?? "",
    ),
  );
}

export function showStrataValue(
  host: Pick<
    DashboardPresentationHost,
    "deployments" | "operations" | "hasServerInventory"
  >,
): boolean {
  return (
    dashboardPreset.current === "strata" &&
    host.deployments.length > 0 &&
    Boolean(host.operations) &&
    host.hasServerInventory
  );
}

// Top placement is only for a homelab whose Node list is settled and empty:
// while inventory loads the notice waits instead of flashing above Nodes.
export function wizardRunTopNoticeValue(
  host: Pick<
    DashboardPresentationHost,
    | "wizardRunNotice"
    | "wizardRunNodeKey"
    | "homelabResolved"
    | "deployments"
    | "operationsResolved"
    | "canonicalInventoryResolved"
    | "canonicalInventoryUnavailable"
    | "hasServerInventory"
  >,
): boolean {
  return (
    Boolean(host.wizardRunNotice) &&
    !host.wizardRunNodeKey &&
    host.homelabResolved &&
    (host.deployments.length === 0 ||
      (host.operationsResolved &&
        (host.canonicalInventoryResolved ||
          host.canonicalInventoryUnavailable) &&
        !host.hasServerInventory))
  );
}

// The Node list renders as cards; its own notices go to its status line
// instead of boxes above it, so the list never has to make way for them.
export function completeListShownValue(
  host: Pick<
    DashboardPresentationHost,
    "deployments" | "operations" | "hasServerInventory" | "showStrata"
  >,
): boolean {
  return (
    host.deployments.length > 0 &&
    Boolean(host.operations) &&
    host.hasServerInventory &&
    !host.showStrata
  );
}

export function listMessagesValue(
  host: Pick<
    DashboardPresentationHost,
    | "completeListShown"
    | "quickActions"
    | "operationsError"
    | "operationsFromCache"
    | "sessionRenewalRequired"
    | "error"
    | "dataStale"
    | "operationsUnavailableOutcome"
    | "reviewStartDeployment"
    | "reconnectOutcome"
    | "decommissionError"
  >,
): NodeMessage[] {
  return buildListMessages({
    completeListShown: host.completeListShown,
    quickActionsError: host.quickActions.error,
    operationsError: host.operationsError,
    operationsFromCache: host.operationsFromCache,
    sessionRenewalRequired: host.sessionRenewalRequired,
    error: host.error,
    dataStale: host.dataStale,
    operationsUnavailableOutcome: host.operationsUnavailableOutcome,
    reviewStartDeployment: host.reviewStartDeployment,
    reviewPhaseOpen: page.url.searchParams.get("phase") === "review",
    reconnectOutcome: host.reconnectOutcome,
    decommissionError: host.decommissionError,
  });
}

export function strataFactsValue(
  host: Pick<
    DashboardPresentationHost,
    "nodeViews" | "operations" | "runtimeJobServer" | "failureServer"
  >,
): StatusFacts {
  return buildStrataFacts({
    nodeViews: host.nodeViews,
    activeAlerts: host.operations?.kpis.active_alerts ?? 0,
    runtimeJobServer: host.runtimeJobServer,
    failureServer: host.failureServer,
  });
}

export function strataRolloutValue(
  host: Pick<
    DashboardPresentationHost,
    "runtimeJobServer" | "restoreCoversRollout" | "rolloutStep" | "operations"
  >,
): StrataRolloutSummary | null {
  return buildStrataRollout({
    runtimeJobServer: host.runtimeJobServer,
    restoreCoversRollout: host.restoreCoversRollout,
    rolloutStep: host.rolloutStep,
    operations: host.operations,
  });
}

export function nodeMessagesValue(
  node: NodeView,
  host: Pick<
    DashboardPresentationHost,
    | "wizardRunNotice"
    | "wizardRunNodeKey"
    | "restoreCoversRollout"
    | "runtimeJobServer"
    | "rolloutStep"
    | "failureServer"
    | "canonicalServers"
    | "latestFailureOutcome"
    | "latestFailureSummary"
  >,
  getWizardRunTitleKey: (run: ActiveWizardRun) => MessageKey,
): NodeMessage[] {
  return buildNodeMessages(node, {
    wizardRunNotice: host.wizardRunNotice,
    wizardRunNodeKey: host.wizardRunNodeKey,
    getWizardRunTitleKey,
    restoreCoversRollout: host.restoreCoversRollout,
    runtimeJobServer: host.runtimeJobServer,
    rolloutStep: host.rolloutStep,
    showsFailure: (server) =>
      checkNodeShowsFailure({
        server,
        failureServer: host.failureServer,
        canonicalServers: host.canonicalServers,
        latestFailureOutcome: host.latestFailureOutcome,
      }),
    latestFailureSummary: host.latestFailureSummary,
  });
}
