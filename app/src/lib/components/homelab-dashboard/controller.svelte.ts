import { page } from "$app/state";
import type { HomelabView } from "#lib/api/homelab.js";
import type { CanonicalServer } from "#lib/api/registry.js";
import type { CanonicalService } from "#lib/api/services.js";
import type { StackCustodyLease } from "#lib/api/stacks.js";
import {
  wizardRunNeedsAttention,
  type ActiveWizardRun,
} from "#lib/api/wizardRuns.js";
import { cleanupActionForFailure } from "#lib/custody/cleanup-action.js";
import {
  buildNodeViews,
  primaryWorkloadKeys,
  type NodeView,
} from "#lib/dashboard/homelab-model.js";
import type { NodeMessage } from "#lib/dashboard/node-messages.js";
import type { StatusFacts } from "#lib/dashboard/strata.js";
import { tr, type MessageKey } from "#lib/i18n.svelte.js";
import type { DashboardServer } from "#lib/server-card-adapter.js";
import { creationHref } from "#lib/server-links.js";
import {
  createAppQuickActions,
  type AppQuickActions,
} from "#lib/services/app-quick-actions.svelte.js";
import { pageBanner } from "#lib/stores/pageBanner.svelte.js";
import type { StackIdentity } from "#lib/stores/stackIdentity.js";
import type { ViewContextDetails } from "#lib/view-context.js";
import { MediaQuery } from "svelte/reactivity";
import {
  loadCanonicalInventoryContext,
  loadOperationsContext,
} from "./controller/context-reads.js";
import {
  registerDashboardEffects,
  registerDashboardMount,
} from "./controller/effects.svelte.js";
import {
  deletionRetriesByItselfValue,
  failureRetryLabelValue,
  failureServerValue,
  homepageReadinessTextValue,
  latestFailureDeploymentValue,
  latestFailureOutcomeValue,
  latestFailureSummaryValue,
  showHomepageReadinessLineValue,
  showLatestFailurePanelValue,
} from "./controller/failure-derived.js";
import {
  createControllerBookkeeping,
  type HomelabDashboardControllerOptions,
} from "./controller/host.js";
import {
  canonicalOnlyServersValue,
  currentRuntimePhaseValue,
  dashboardConnectedServerCountValue,
  dashboardHealthyServerCountValue,
  dashboardRunningServiceCountValue,
  dashboardServerCountValue,
  dashboardServersValue,
  dashboardServiceCountValue,
  deploymentNameValue,
  failedRolloutRestartableValue,
  hasServerInventoryValue,
  homelabNameValue,
  nodeHrefValue,
  restorableDeploymentsValue,
  restoreCoversRolloutValue,
  reviewStartDeploymentValue,
  rolloutStepValue,
  showRuntimeProgressValue,
} from "./controller/inventory-derived.js";
import {
  loadDashboard,
  refreshDashboardContext as runRefreshDashboardContext,
  refreshHomelabDeployments,
  refreshWizardRun as runRefreshWizardRun,
} from "./controller/loaders.js";
import {
  completeListShownValue,
  linkLinesValue,
  listMessagesValue,
  memberConfirmationOpenValue,
  nodeMessagesValue,
  runtimeJobServerValue,
  showStrataValue,
  strataFactsValue,
  strataQuickActionsValue,
  strataRolloutValue,
  viewContextValue,
  wizardRunTopNoticeValue,
} from "./controller/presentation-derived.js";
import {
  assignWorkerToDeploymentAction,
  decommissionLeaseAction,
  reconnectManagedRuntimeAction,
  resolveLeaseAction,
  retryDestroyCleanupAction,
  retryOperationsAction,
  startConfirmAtHomeAction,
  startRolloutAction,
} from "./controller/runtime-actions.js";
import {
  buildOperationsUnavailableOutcome,
  findWizardRunNodeKey,
  resolveServicesEmptyReason,
} from "./messages.js";
import { isDashboardServer } from "./operations.js";
import { DashboardPeopleLoader } from "./people-loader.svelte.js";
import { DashboardServiceSheet } from "./service-sheet.svelte.js";
import type {
  DashboardLinkLine,
  DashboardOperations,
  ReconnectOutcome,
  StackDashboardItem,
  StrataRolloutSummary,
} from "./types.js";

export class HomelabDashboardController {
  loading = $state(true);
  // Section-level latches, deliberately NOT one dashboard-wide gate.
  operationsResolved = $state(false);
  error = $state<string | null>(null);
  /** Last verified data is on screen but the refresh behind it failed. */
  dataStale = $state(false);
  // Automatic retry countdown so retries stay visible rather than silent.
  loadRetryAt = $state<number | null>(null);
  loadRetrySeconds = $state<number | null>(null);
  sessionRenewalRequired = $state(false);
  sessionRenewalBodyKey = $state<MessageKey | undefined>(undefined);
  operations = $state<DashboardOperations | null>(null);
  // Cached snapshot shown until reconfirmed; see `operationsEvidenceFresh`.
  operationsFromCache = $state(false);
  canonicalServers = $state<CanonicalServer[]>([]);
  canonicalServices = $state<CanonicalService[]>([]);
  canonicalInventoryUnavailable = $state(false);
  canonicalInventoryResolved = $state(false);
  operationsError = $state<string | null>(null);
  operationsUnreachable = $state(false);
  assigningWorkerId = $state<string | null>(null);
  cleaningCustodyLeaseId = $state<string | null>(null);
  reconnectingLeaseId = $state<string | null>(null);
  reconnectOutcome = $state<ReconnectOutcome | null>(null);
  resolvingCustodyLeaseId = $state<string | null>(null);
  decommissionError = $state<string | null>(null);
  retryingOperations = $state(false);
  rolloutLoading = $state(false);
  deployments = $state<StackDashboardItem[]>([]);
  homelab = $state<HomelabView | null>(null);
  homelabResolved = $state(false);
  // Active wizard run (ledger-backed): drives the resume banner (plan D6).
  activeWizardRun = $state<ActiveWizardRun | null>(null);
  restoreStates = $state<Record<string, string>>({});
  // The Cloud server's confirmation at home (S6a2).
  confirmStarting = $state<string | null>(null);
  confirmError = $state<string | null>(null);

  readonly quickActions: AppQuickActions;
  readonly people = new DashboardPeopleLoader();
  readonly serviceSheet: DashboardServiceSheet;

  private readonly getStackIdentity: () => StackIdentity | null;
  private readonly getWizardRunTitleKey: (run: ActiveWizardRun) => MessageKey;
  private readonly wideViewport = new MediaQuery("min-width: 48rem");
  private readonly bookkeeping = createControllerBookkeeping();

  // Stack-scoped mutation flows require a single deployment; inventory reads
  // always aggregate across every deployment.
  readonly singleDeployment = $derived<StackDashboardItem | null>(
    this.deployments.length === 1 ? (this.deployments[0] ?? null) : null,
  );
  readonly deploymentIds = $derived(
    new Set(this.deployments.map((item) => item.id)),
  );
  readonly homelabName = $derived.by(() =>
    homelabNameValue(this.getStackIdentity(), this.homelab),
  );
  readonly homelabTitle = $derived(
    this.homelabResolved
      ? this.homelabName || tr("ui.homelabDashboardPage.yourHomelab")
      : "",
  );
  readonly bannerHosted = $derived(
    pageBanner.hosted && !this.wideViewport.current,
  );
  readonly currentRuntimePhase = $derived(
    currentRuntimePhaseValue(this.operations),
  );
  readonly rolloutStep = $derived(rolloutStepValue(this.operations));
  readonly showRuntimeProgress = $derived.by(() =>
    showRuntimeProgressValue(this.operations, this.currentRuntimePhase),
  );
  // Mutation authority comes exclusively from fresh canonical operations.
  readonly operationsEvidenceFresh = $derived(
    Boolean(
      this.operations && !this.operationsError && !this.operationsFromCache,
    ),
  );
  readonly failedRolloutRestartable = $derived.by(() =>
    failedRolloutRestartableValue(this),
  );
  readonly canRollout = $derived(
    this.operationsEvidenceFresh &&
      (this.operations?.readiness?.can_start === true ||
        this.failedRolloutRestartable),
  );
  readonly operationServers = $derived<DashboardServer[]>(
    this.operations?.servers ?? [],
  );
  readonly operationDashboardServers = $derived(
    this.operationServers.filter(isDashboardServer),
  );
  readonly dashboardServers = $derived.by<DashboardServer[]>(() =>
    dashboardServersValue(this),
  );
  readonly dashboardServiceCount = $derived(dashboardServiceCountValue(this));
  readonly dashboardRunningServiceCount = $derived(
    dashboardRunningServiceCountValue(this),
  );
  readonly canonicalOnlyServers = $derived.by<CanonicalServer[]>(() =>
    canonicalOnlyServersValue(this),
  );
  readonly canonicalInventoryAuthoritative = $derived(
    this.canonicalInventoryResolved && !this.canonicalInventoryUnavailable,
  );
  readonly dashboardServerCount = $derived(dashboardServerCountValue(this));
  readonly dashboardConnectedServerCount = $derived(
    dashboardConnectedServerCountValue(this),
  );
  readonly dashboardHealthyServerCount = $derived(
    dashboardHealthyServerCountValue(this),
  );
  readonly servicesEmptyReason = $derived(
    resolveServicesEmptyReason(this.dashboardServers),
  );
  readonly custodyLeases = $derived<StackCustodyLease[]>(
    this.operations?.custodyLeases ?? [],
  );
  readonly failedCleanupAction = $derived(
    cleanupActionForFailure(
      this.custodyLeases,
      this.operations?.latestFailure?.lease_id,
    ),
  );
  readonly hasServerInventory = $derived(hasServerInventoryValue(this));
  readonly askedRestoreId = $derived(
    page.url.searchParams.get("restore") ?? "",
  );
  readonly restorableDeployments = $derived(restorableDeploymentsValue(this));
  readonly restoreLeads = $derived(
    Object.values(this.restoreStates).some((state) =>
      ["offer", "running"].includes(state),
    ),
  );
  readonly restoreCoversRollout = $derived.by(() =>
    restoreCoversRolloutValue(this),
  );
  readonly reviewStartDeployment = $derived.by<StackDashboardItem | null>(() =>
    reviewStartDeploymentValue(this, this.bookkeeping.operationsByDeployment),
  );
  readonly latestFailureDeployment = $derived.by(() =>
    latestFailureDeploymentValue(this.operations, this.deployments),
  );
  readonly latestFailureOutcome = $derived(
    latestFailureOutcomeValue(this.operations, this.latestFailureDeployment),
  );
  readonly failureRetryLabel = $derived.by(() => failureRetryLabelValue(this));
  readonly showLatestFailurePanel = $derived.by(() =>
    showLatestFailurePanelValue(this),
  );
  readonly viewContext = $derived.by<ViewContextDetails | null>(() =>
    viewContextValue(this),
  );
  readonly failureServer = $derived(failureServerValue(this));
  readonly runtimeJobServer = $derived(runtimeJobServerValue(this));
  readonly showHomepageReadinessLine = $derived.by(() =>
    showHomepageReadinessLineValue(
      this.operations,
      this.showLatestFailurePanel,
    ),
  );
  readonly homepageReadinessText = $derived(homepageReadinessTextValue(this));
  readonly deletionRetriesByItself = $derived(
    deletionRetriesByItselfValue(this.operations),
  );
  readonly latestFailureSummary = $derived(latestFailureSummaryValue(this));
  readonly operationsUnavailableOutcome = $derived(
    buildOperationsUnavailableOutcome(
      this.operationsError,
      this.operationsUnreachable,
    ),
  );
  readonly strataQuickActions = $derived.by(() =>
    strataQuickActionsValue(this),
  );
  readonly linkLines = $derived<DashboardLinkLine[]>(
    linkLinesValue(this.deployments),
  );
  readonly memberConfirmationOpen = $derived(
    memberConfirmationOpenValue(this.deployments),
  );
  readonly showStrata = $derived(showStrataValue(this));
  readonly nodeViews = $derived<NodeView[]>(
    buildNodeViews(
      this.dashboardServers,
      this.canonicalOnlyServers,
      this.canonicalServers,
      this.canonicalServices,
      primaryWorkloadKeys(this.deployments),
    ),
  );
  readonly wizardRunNotice = $derived(
    this.activeWizardRun && wizardRunNeedsAttention(this.activeWizardRun)
      ? this.activeWizardRun
      : null,
  );
  readonly wizardRunNodeKey = $derived(
    findWizardRunNodeKey({
      wizardRunNotice: this.wizardRunNotice,
      hasServerInventory: this.hasServerInventory,
      nodeViews: this.nodeViews,
    }),
  );
  readonly wizardRunTopNotice = $derived(wizardRunTopNoticeValue(this));
  readonly completeListShown = $derived(completeListShownValue(this));
  readonly listMessages = $derived.by<NodeMessage[]>(() =>
    listMessagesValue(this),
  );
  readonly strataFacts = $derived<StatusFacts>(strataFactsValue(this));
  readonly strataRollout = $derived<StrataRolloutSummary | null>(
    strataRolloutValue(this),
  );

  constructor(options: HomelabDashboardControllerOptions) {
    this.getStackIdentity = options.getStackIdentity;
    this.getWizardRunTitleKey = options.getWizardRunTitleKey;

    // Quick actions on the Node cards' application cards (Restart, Stack it, …).
    const { provider: quickActions, start: startQuickActions } =
      createAppQuickActions({
        refresh: () => loadCanonicalInventoryContext(this, this.bookkeeping),
        services: () => this.canonicalServices,
      });
    this.quickActions = quickActions;

    this.serviceSheet = new DashboardServiceSheet({
      getServices: () => this.canonicalServices,
      getNodeViews: () => this.nodeViews,
    });

    registerDashboardEffects(this, this.bookkeeping);
    registerDashboardMount(this, this.bookkeeping, startQuickActions);
  }

  load = () => loadDashboard(this, this.bookkeeping);

  refreshDashboardContext = () =>
    runRefreshDashboardContext(this, this.bookkeeping);

  retryOperations = () =>
    retryOperationsAction(this, () =>
      loadOperationsContext(this, this.bookkeeping, this.deployments),
    );

  assignWorkerToDeployment = (
    kitDeploymentId: string | undefined,
    workerId: string,
  ) => assignWorkerToDeploymentAction(this, kitDeploymentId, workerId);

  startRollout = (deploymentId = this.singleDeployment?.id) =>
    startRolloutAction(this, deploymentId);

  reconnectManagedRuntime = (leaseId: string | undefined) =>
    reconnectManagedRuntimeAction(this, leaseId);

  decommissionCustodyLease = (leaseId: string | undefined) =>
    decommissionLeaseAction(this, leaseId);

  resolveCustodyLease = (lease: StackCustodyLease) =>
    resolveLeaseAction(this, lease);

  retryDestroyCleanup = () => retryDestroyCleanupAction(this);

  startConfirmAtHome = (deploymentId: string) =>
    startConfirmAtHomeAction(this, deploymentId, () =>
      refreshHomelabDeployments(this),
    );

  refreshWizardRun = () => runRefreshWizardRun(this);

  addServerHref = (): string => {
    return creationHref("add-server", {
      deploymentId: this.singleDeployment?.id,
    });
  };

  deploymentName = (deploymentId: string): string =>
    deploymentNameValue(this.deployments, deploymentId);

  nodeHref = (node: NodeView): string =>
    nodeHrefValue(node, this.deploymentIds);

  nodeMessages = (node: NodeView): NodeMessage[] =>
    nodeMessagesValue(node, this, this.getWizardRunTitleKey);

  setRestoreState = (deploymentId: string, state: string) => {
    this.restoreStates[deploymentId] = state;
  };
}
