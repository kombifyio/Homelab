import type { CanonicalServer } from "#lib/api/registry.js";
import type { ActiveWizardRun } from "#lib/api/wizardRuns.js";
import type { NodeView } from "#lib/dashboard/homelab-model.js";
import type { NodeMessage } from "#lib/dashboard/node-messages.js";
import type { StatusFacts } from "#lib/dashboard/strata.js";
import { tr, trn, type MessageKey } from "#lib/i18n.svelte.js";
import {
  actionableServerOutcome,
  canonicalServerFor,
  serverForOperationTarget,
  statusLabel,
  type DashboardServer,
} from "#lib/server-card-adapter.js";
import { creationHref } from "#lib/server-links.js";
import {
  resolveGuidance,
  type ServerOutcome,
} from "#lib/support/server-outcome.js";
import { isBackupCopyNotFinished } from "#lib/wizard/provider-errors.js";
import { jobStepLabel } from "#lib/wizard/task-status.js";
import { isSameServer } from "./operations.js";
import type {
  DashboardFailure,
  DashboardOperations,
  DashboardQuickAction,
  ReconnectOutcome,
  StackDashboardItem,
  StrataRolloutSummary,
} from "./types.js";

// An empty service list on a healthy, connected server is a fact about the
// host, and the operator can only act on it once the dashboard says which
// of the two service sources produced nothing. "No runtime services
// reported" alone reads like a broken dashboard.
export function resolveServicesEmptyReason(
  dashboardServers: readonly DashboardServer[],
): string {
  if (dashboardServers.length === 0) {
    return tr("ui.homelabDashboardPage.noNodeHasReportedAn");
  }
  const agentVersions = [
    ...new Set(
      dashboardServers
        .map((server) => server.capabilities?.agent_version?.trim())
        .filter((version): version is string => Boolean(version)),
    ),
  ];
  const agentEvidence =
    agentVersions.length > 0
      ? trn("ui.homelab.agentVersions", agentVersions.length, {
          versions: agentVersions.join(", "),
        })
      : tr("ui.homelabDashboardPage.theAgentVersionWasNot");
  const manifestSeen = dashboardServers.some(
    (server) => server.capabilities?.stackkit_manifest_observed === true,
  );
  const discoveryRan = dashboardServers.some(
    (server) => server.capabilities?.service_discovery_observed === true,
  );
  if (manifestSeen && discoveryRan) {
    return [
      tr("ui.homelabDashboardPage.bothServiceSourcesReportedAn"),
      agentEvidence,
    ].join(" ");
  }
  if (manifestSeen) {
    return [
      tr("ui.homelabDashboardPage.theStackkitManifestSourceReported"),
      agentEvidence,
    ].join(" ");
  }
  if (discoveryRan) {
    return [
      tr("ui.homelabDashboardPage.agentDiscoveryReportedNoRunning"),
      agentEvidence,
    ].join(" ");
  }
  return [
    tr("ui.homelab.noSourceObserved"),
    agentEvidence,
    tr("ui.homelabDashboardPage.openTheNodeDetailsTo"),
  ].join(" ");
}

// A StackKit rollout runs on exactly one server, so its failure and its
// progress belong on that Node's card. Null keeps them as a page-level
// notice under the health strip (e.g. before any Node is registered).
// The backend already resolved the target (T1-T4 in stack_operations.go);
// this only maps it onto the rendered cards. While any Node exists the
// failure is never a page-level banner: an unmatched target falls back to
// its deployment's Node, then to the first Node. The compact page notice
// remains only when there is no Node at all.
export function resolveFailureServer(params: {
  showLatestFailurePanel: boolean;
  latestFailureOutcome: ServerOutcome | null;
  latestFailure: DashboardFailure | null | undefined;
  dashboardServers: readonly DashboardServer[];
}): DashboardServer | null {
  if (!params.showLatestFailurePanel || !params.latestFailureOutcome) {
    return null;
  }
  const failure = params.latestFailure;
  const stackServers = params.dashboardServers.filter(
    (server) => server.assignment === "stack",
  );
  const direct = serverForOperationTarget(failure, stackServers);
  if (direct) return direct;
  return (
    stackServers.find(
      (server) => server.kit_deployment_id === failure?.kit_deployment_id,
    ) ?? null
  );
}

export function resolveRuntimeJobServer(params: {
  showRuntimeProgress: boolean;
  currentJob: DashboardOperations["currentJob"];
  deployments: readonly StackDashboardItem[];
  dashboardServers: readonly DashboardServer[];
}): DashboardServer | null {
  if (!params.showRuntimeProgress) return null;
  return serverForOperationTarget(
    {
      ...params.currentJob,
      kit_deployment_id:
        params.currentJob?.kit_deployment_id ||
        (params.deployments.length === 1
          ? params.deployments[0]!.id
          : undefined),
    },
    params.dashboardServers.filter((server) => server.assignment === "stack"),
  );
}

// The card already shows its own last outcome; do not repeat the same
// failure under it.
export function nodeShowsFailure(params: {
  server: DashboardServer;
  failureServer: DashboardServer | null;
  canonicalServers: readonly CanonicalServer[];
  latestFailureOutcome: ServerOutcome | null;
}): boolean {
  if (!isSameServer(params.failureServer, params.server)) return false;
  const own = actionableServerOutcome(
    params.server,
    canonicalServerFor(params.server, [...params.canonicalServers]),
  );
  return !own || own.reasonCode !== params.latestFailureOutcome?.reasonCode;
}

// The API's readiness message is English log text. The page says the next
// step in the reader's language, and says nothing when there is none.
export function resolveHomepageReadinessText(params: {
  readinessStatus: string | undefined;
  canStart: boolean | undefined;
  dashboardConnectedServerCount: number;
}): string {
  const status = (params.readinessStatus || "").trim().toLowerCase();
  switch (status) {
    case "waiting_for_servers":
      return tr("ui.homelab.readinessConnectServers");
    case "waiting_for_server":
      // The server counts right below read the inventory, which can already
      // show a connected server that is not assigned to this deployment.
      return params.dashboardConnectedServerCount > 0
        ? ""
        : tr("ui.homelab.readinessNoServer");
    case "waiting_for_home":
      return tr("ui.homelab.readinessFinishHome");
    case "waiting_for_managed_runtime":
      return tr("ui.homelab.readinessCloudServerStarting");
    case "waiting_for_assignment":
      return tr("ui.homelab.readinessAssignServer");
    case "busy":
      return tr("ui.homelab.readinessBusy");
    case "ready":
      return params.canStart ? tr("ui.homelab.readinessReview") : "";
    default:
      return "";
  }
}

// One-line header for the collapsed failure panel below the server list.
export function resolveLatestFailureSummary(params: {
  failure: DashboardFailure | null | undefined;
  latestFailureOutcome: ServerOutcome | null;
  latestFailureDeployment: StackDashboardItem | null;
  connectedServers: number | undefined;
  deletionRetriesByItself: boolean;
}): string {
  const failure = params.failure;
  if (!failure) return "";
  // The step it stopped at, else the kind of error; the server's own text
  // stands in the details.
  const detail =
    jobStepLabel(failure.step) ??
    params.latestFailureOutcome?.userGuidance?.title ??
    failure.job_id;
  if (params.deletionRetriesByItself) {
    return tr("ui.providerErrors.serverNotDeletedYet");
  }
  if (
    isBackupCopyNotFinished(
      `${failure.reason ?? ""} ${failure.message ?? ""} ${failure.error ?? ""}`,
    )
  ) {
    return tr("ui.providerErrors.backupCopyNotFinished");
  }
  const type = (failure.type || "").trim().toLowerCase();
  if (type === "remote_enrollment") {
    return tr("ui.homelab.sshFailed", { detail });
  }
  if (
    params.latestFailureDeployment?.server_provisioning_mode ===
      "connect-remote" &&
    (params.connectedServers ?? 0) > 0 &&
    (type === "provision" || type === "deploy")
  ) {
    return tr("ui.homelab.preparationFailed", { detail });
  }
  return tr("ui.homelab.latestFailed", { detail });
}

export function buildOperationsUnavailableOutcome(
  operationsError: string | null,
  operationsUnreachable: boolean,
): ServerOutcome | null {
  if (!operationsError) return null;
  return {
    status: "degraded",
    reasonCode: "operations_unavailable",
    capability: "homelab.server.operations",
    retryable: true,
    userGuidance: operationsUnreachable
      ? {
          title: tr("ui.homelabDashboardPage.runtimeUnreachableTitle"),
          body: tr("ui.homelabDashboardPage.runtimeUnreachableBody"),
          nextSteps: [
            {
              id: "ops-retry",
              label: tr("ui.homelabDashboardPage.retry"),
              kind: "retry",
            },
          ],
        }
      : {
          title: tr("ui.homelabDashboardPage.operationsDataIsNotAvailable2"),
          body: operationsError,
          nextSteps: [
            {
              id: "ops-retry",
              label: tr("ui.homelabDashboardPage.retry"),
              kind: "retry",
            },
          ],
        },
  };
}

// The "+" behind each Strata figure: the quickest way from the overview to
// the form that grows it.
export function buildStrataQuickActions(params: {
  deploymentsCount: number;
  homelabResolved: boolean;
  bannerHosted: boolean;
  singleDeployment: StackDashboardItem | null;
  addServerHref: string;
  origin: string;
}):
  | Partial<Record<"servers" | "services" | "devices", DashboardQuickAction[]>>
  | undefined {
  if (
    params.deploymentsCount === 0 ||
    !params.homelabResolved ||
    params.bannerHosted
  ) {
    return undefined;
  }
  const homelabSettings = params.singleDeployment
    ? `/settings?tab=homelab&kit_deployment_id=${encodeURIComponent(params.singleDeployment.id)}`
    : "/settings?tab=homelab";
  return {
    servers: [
      {
        id: "add-server",
        label: tr("ui.homelab.newNode"),
        href: params.addServerHref,
        testId: "add-server-button",
        anchor: "homelab-add-server",
      },
    ],
    services: [
      {
        id: "add-apps",
        label: tr("ui.strata.addApps"),
        href: creationHref("add-use-cases"),
        testId: "strata-add-apps",
      },
    ],
    devices: [
      {
        id: "invite-person",
        label: tr("ui.strata.invitePerson"),
        hint: tr("ui.strata.invitePersonHint"),
        href: homelabSettings,
        testId: "strata-invite-person",
      },
      {
        id: "open-on-phone",
        label: tr("ui.strata.openOnPhone"),
        hint: tr("ui.strata.openOnPhoneHint"),
        qr: params.origin,
        testId: "strata-open-on-phone",
      },
      {
        id: "all-devices",
        label: tr("ui.strata.manageDevices"),
        href: "/actors",
        testId: "strata-manage-devices",
      },
    ],
  };
}

// The wizard run's notice belongs to the one Node its rollout targets: the
// job's server, else a Node of the run's deployment. Only a homelab with no
// Node at all shows it at the top.
export function findWizardRunNodeKey(params: {
  wizardRunNotice: ActiveWizardRun | null;
  hasServerInventory: boolean;
  nodeViews: readonly NodeView[];
}): string | null {
  const run = params.wizardRunNotice;
  if (!run || !params.hasServerInventory || params.nodeViews.length === 0) {
    return null;
  }
  const target = run.target_server_id || run.node_id || "";
  const node =
    (target &&
      params.nodeViews.find(
        (candidate) =>
          candidate.server?.id === target ||
          candidate.nodeId === target ||
          candidate.canonical?.id === target,
      )) ||
    params.nodeViews.find(
      (candidate) => candidate.deploymentId === run.kit_deployment_id,
    ) ||
    params.nodeViews[0];
  return node?.key ?? null;
}

// What one Node card has to say, as one line each. The card shows the most
// severe line in its fixed status line; the details open only on click.
export function buildNodeMessages(
  node: NodeView,
  context: {
    wizardRunNotice: ActiveWizardRun | null;
    wizardRunNodeKey: string | null;
    getWizardRunTitleKey: (run: ActiveWizardRun) => MessageKey;
    restoreCoversRollout: boolean;
    runtimeJobServer: DashboardServer | null;
    rolloutStep: string | null | undefined;
    showsFailure: (server: DashboardServer) => boolean;
    latestFailureSummary: string;
  },
): NodeMessage[] {
  const messages: NodeMessage[] = [];
  const run = context.wizardRunNotice;
  if (run && node.key === context.wizardRunNodeKey) {
    const failed = run.status === "failed";
    messages.push({
      id: "wizard-run",
      kind: "wizard-run",
      tone: failed ? "warning" : "info",
      summary:
        (!failed && jobStepLabel(run.job?.step)) ||
        tr(context.getWizardRunTitleKey(run)),
    });
  }
  const server = node.server;
  if (server) {
    if (
      server.assignment === "stack" &&
      !context.restoreCoversRollout &&
      isSameServer(context.runtimeJobServer, server)
    ) {
      messages.push({
        id: "rollout",
        kind: "rollout",
        tone: "info",
        summary: context.rolloutStep ?? tr("ui.homelab.runtimeRollout"),
      });
    }
    if (
      server.assignment === "stack" &&
      !context.restoreCoversRollout &&
      context.showsFailure(server)
    ) {
      messages.push({
        id: "latest-failure",
        kind: "latest-failure",
        tone: "error",
        summary: context.latestFailureSummary,
      });
    }
    if (server.precheck_state === "failed") {
      messages.push({
        id: "precheck",
        kind: "precheck",
        tone: "error",
        summary: tr("ui.node.precheckFailed"),
      });
    }
  } else if (node.canonical) {
    messages.push({
      id: "telemetry",
      kind: "telemetry",
      tone: "warning",
      summary: tr("ui.node.noTelemetry"),
    });
  }
  const home = node.canonical?.home;
  if (home && home.state !== "joined") {
    messages.push({
      id: "own-home",
      kind: "own-home",
      tone:
        home.state === "failed" || home.state === "blocked"
          ? "warning"
          : "info",
      summary: tr(`serverHome.notice.${home.state}`),
    });
  }
  const outcome = actionableServerOutcome(node.server, node.canonical);
  if (outcome) {
    messages.push({
      id: "outcome",
      kind: "outcome",
      tone: outcome.status === "failed" ? "error" : "warning",
      summary:
        resolveGuidance(outcome).title || tr("ui.nodeMessage.needsAttention"),
    });
  }
  return messages;
}

// Messages about the Node list itself, shown in the status line below it.
export function buildListMessages(params: {
  completeListShown: boolean;
  quickActionsError: string | null;
  operationsError: string | null;
  operationsFromCache: boolean;
  sessionRenewalRequired: boolean;
  error: string | null;
  dataStale: boolean;
  operationsUnavailableOutcome: ServerOutcome | null;
  reviewStartDeployment: StackDashboardItem | null;
  reviewPhaseOpen: boolean;
  reconnectOutcome: ReconnectOutcome | null;
  decommissionError: string | null;
}): NodeMessage[] {
  const messages: NodeMessage[] = [];
  if (params.completeListShown) {
    if (params.quickActionsError) {
      messages.push({
        id: "app-action-failed",
        kind: "app-action-failed",
        tone: "error",
        summary: params.quickActionsError,
      });
    }
    if (params.operationsError) {
      messages.push({
        id: "evidence-stale",
        kind: "evidence-stale",
        tone: "warning",
        summary: tr("ui.homelab.evidenceStale"),
      });
    } else if (params.operationsFromCache) {
      messages.push({
        id: "reconfirming",
        kind: "reconfirming",
        tone: "info",
        summary: tr("ui.homelab.reconfirming"),
      });
    }
    if (!params.sessionRenewalRequired && !params.error && params.dataStale) {
      messages.push({
        id: "stale",
        kind: "stale",
        tone: "warning",
        summary: tr("ui.homelabDashboardPage.lastVerifiedStateRetainedThe"),
      });
    }
    if (params.operationsUnavailableOutcome) {
      messages.push({
        id: "operations-unavailable",
        kind: "operations-unavailable",
        tone: "error",
        summary:
          resolveGuidance(params.operationsUnavailableOutcome).title ||
          tr("ui.homelab.evidenceStale"),
      });
    }
    if (params.reviewStartDeployment) {
      messages.push({
        id: "rollout-ready",
        kind: "rollout-ready",
        tone: "info",
        summary: tr("ui.homelab.nodeConnected"),
        startOpen: params.reviewPhaseOpen,
      });
    }
  }
  if (params.reconnectOutcome) {
    messages.push({
      id: "reconnect-outcome",
      kind: "reconnect-outcome",
      tone:
        params.reconnectOutcome.tone === "error"
          ? "error"
          : params.reconnectOutcome.tone === "warning"
            ? "warning"
            : "info",
      summary: params.reconnectOutcome.title,
    });
  }
  if (params.decommissionError) {
    messages.push({
      id: "decommission-error",
      kind: "decommission-error",
      tone: "error",
      summary: params.decommissionError,
    });
  }
  return messages;
}

const UNHEALTHY_CONNECTIONS = new Set([
  "offline",
  "stale",
  "degraded",
  "revoked",
]);

export function nodeNameForServer(
  nodeViews: readonly NodeView[],
  server: DashboardServer | null,
): string | null {
  if (!server) return null;
  return (
    nodeViews.find(
      (node) =>
        node.server?.id === server.id &&
        node.server.kit_deployment_id === server.kit_deployment_id,
    )?.name ?? null
  );
}

export function buildStrataFacts(params: {
  nodeViews: readonly NodeView[];
  activeAlerts: number;
  runtimeJobServer: DashboardServer | null;
  failureServer: DashboardServer | null;
}): StatusFacts {
  return {
    nodes: params.nodeViews.length,
    unhealthyNodes: params.nodeViews.filter(
      (node) =>
        node.axes.health === "degraded" ||
        node.axes.health === "unhealthy" ||
        UNHEALTHY_CONNECTIONS.has(node.axes.connection),
    ).length,
    alerts: params.activeAlerts,
    rolloutNode: nodeNameForServer(params.nodeViews, params.runtimeJobServer),
    failureNode: nodeNameForServer(params.nodeViews, params.failureServer),
  };
}

export function buildStrataRollout(params: {
  runtimeJobServer: DashboardServer | null;
  restoreCoversRollout: boolean;
  rolloutStep: string | null | undefined;
  operations: DashboardOperations | null;
}): StrataRolloutSummary | null {
  if (!params.runtimeJobServer || params.restoreCoversRollout) return null;
  return {
    nodeKey: `${params.runtimeJobServer.kit_deployment_id}:${params.runtimeJobServer.id}`,
    label:
      params.rolloutStep ??
      tr("dashboard.rollout.label", {
        phase: statusLabel(
          params.operations?.runtimeLifecycle?.current_phase ||
            params.operations?.currentJob?.step ||
            "pending",
        ),
      }),
    progress: Math.max(
      0,
      Math.min(100, params.operations?.currentJob?.progress ?? 0),
    ),
  };
}
