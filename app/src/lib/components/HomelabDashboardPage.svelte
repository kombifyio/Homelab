<script lang="ts">
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import { formatPercent, tr, trn, type MessageKey } from "#lib/i18n.svelte.js";
  import { onDestroy, onMount } from "svelte";
  import type { ServiceDetailTab } from "@kombiverselabs/ui/service";
  import { createAppQuickActions } from "#lib/services/app-quick-actions.svelte.js";
  import {
    readSectionCache,
    writeSectionCache,
  } from "#lib/data/sectionCache.js";

  const CACHE_HOMELAB = "stacks:homelab";
  const CACHE_OPERATIONS = "stacks:operations";
  import { isCancelledRequestError, parseApiError } from "#lib/api/errors.js";
  import { onHostRefresh } from "#lib/stores/postMessageBridge.js";
  import { useViewContextOverlay } from "#lib/stores/viewContext.svelte.js";
  import type { ViewContextDetails } from "#lib/view-context.js";
  import { goto, pushState } from "$app/navigation";
  import { page } from "$app/state";
  import { authHandler } from "#lib/stores/authHandler.svelte.js";
  import { authStore } from "#lib/stores/auth.svelte.js";
  import SessionRenewalPanel from "#lib/components/SessionRenewalPanel.svelte";
  import {
    assignStackWorker,
    decommissionMonthlyRuntime,
    deployStack,
    getStackOperations,
    provisionStack,
    reconnectMonthlyRuntime,
    resolveMonthlyRuntimeCustody,
    resumeRemoteEnrollment,
    retryStackRollout,
    confirmCloudServerAtHome,
    isModernDeployment,
    type MonthlyRuntimeStatus,
    type KitDeployment,
    type StackOperationServer,
    type StackCustodyLease,
    type StackOperationsPayload,
  } from "#lib/api/stacks.js";
  import {
    getHomelab,
    chosenHomelabName,
    type HomelabView,
  } from "#lib/api/homelab.js";
  import { stackIdentity } from "#lib/stores/stackIdentity.js";
  import { MediaQuery } from "svelte/reactivity";
  import {
    pageBanner,
    usePageBanner,
  } from "#lib/stores/pageBanner.svelte.js";
  import HomelabTitle from "#lib/components/dashboard/HomelabTitle.svelte";
  import { StatusState } from "@kombiverselabs/ui/states";
  import { modernHeaderLines } from "#lib/dashboard/modern-link.js";
  import { dashboardGreeting } from "#lib/dashboard/greeting.js";
  import {
    getActiveWizardRun,
    wizardRunNeedsAttention,
    type ActiveWizardRun,
  } from "#lib/api/wizardRuns.js";
  import WizardRunBanner, {
    wizardRunTitleKey,
  } from "#lib/components/WizardRunBanner.svelte";
  import type { NodeMessage } from "#lib/dashboard/node-messages.js";
  import { confirmInApp } from "#lib/dialogs/in-app-dialog.js";
  import { cleanupActionForFailure } from "#lib/custody/cleanup-action.js";
  import {
    actionableServerOutcome,
    canonicalServerFor,
    serverForOperationTarget,
    statusLabel,
    type DashboardServer,
  } from "#lib/server-card-adapter.js";
  import { ServerCard } from "@kombiverselabs/ui/server";
  import CompleteDashboard from "#lib/components/dashboard/CompleteDashboard.svelte";
  import StrataDashboard from "#lib/components/dashboard/StrataDashboard.svelte";
  import NodeActions from "#lib/components/dashboard/NodeActions.svelte";
  import ApplicationDetailSheet from "#lib/components/dashboard/ApplicationDetailSheet.svelte";
  import CustodyLeasesPanel from "#lib/components/dashboard/CustodyLeasesPanel.svelte";
  import HomeRestore from "#lib/components/home-restore/HomeRestore.svelte";
  import {
    buildNodeViews,
    primaryWorkloadKeys,
    serviceState,
    type NodeView,
  } from "#lib/dashboard/homelab-model.js";
  import {
    loadDevices,
    loadPeople,
    PEOPLE_REREAD_MS,
    PEOPLE_REREADS,
    type DeviceEntry,
    type PersonEntry,
    type SectionState,
  } from "#lib/dashboard/people.js";
  import type { StatusFacts } from "#lib/dashboard/strata.js";
  import { dashboardPreset } from "#lib/stores/dashboardPreset.svelte.js";
  import { SettingsRow, SettingsSection } from "@kombiverselabs/ui/settings";
  import Button from "#lib/components/ui/Button.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import { creationHref, serverDetailHref } from "#lib/server-links.js";
  import type { QuickAction } from "#lib/components/dashboard/KpiQuickAdd.svelte";
  import {
    AlertTriangle,
    HeartPulse,
    MonitorSmartphone,
    Play,
    Plus,
    RefreshCw,
    Server,
    Waypoints,
  } from "@lucide/svelte";
  import GuidancePanel from "#lib/components/hub/GuidancePanel.svelte";
  import FailureNotice from "#lib/components/dashboard/FailureNotice.svelte";
  import ServerHomeCard from "#lib/components/server-home/ServerHomeCard.svelte";
  import {
    outcomeFromLatestFailure,
    resolveGuidance,
    retryDispatchFor,
    type ServerOutcome,
  } from "#lib/support/server-outcome.js";
  import {
    isBackupCopyNotFinished,
    isProviderDeletionPending,
  } from "#lib/wizard/provider-errors.js";
  import { jobStepLabel } from "#lib/wizard/task-status.js";
  import { isManagedRuntimeServer } from "#lib/managed-runtime-server.js";
  import {
    getOrCreateStackActionIdempotency,
    settleStackActionIdempotency,
    type StackIdempotentAction,
  } from "#lib/idempotency/managed-runtime.js";
  import {
    listCanonicalServers,
    isCurrentCanonicalServer,
    type CanonicalServer,
  } from "#lib/api/registry.js";
  import {
    listCanonicalServices,
    type CanonicalService,
  } from "#lib/api/services.js";

  let loading = $state(true);
  // Section-level latches, deliberately NOT one dashboard-wide gate.
  //
  // A single latch, flipped once at the very end of load(), meant the fastest
  // section still waited for the slowest before it could appear at all: the
  // requests ran in parallel but the PAINT did not, so splitting the fetches
  // changed nothing on screen. Each section now reveals itself when its own
  // evidence lands. `homelabResolved` further down is the other one; the
  // top wizard-run notice waits on both instead of flashing above the Nodes.
  let operationsResolved = $state(false);
  let error = $state<string | null>(null);
  /** Last verified data is on screen but the refresh behind it failed. */
  let dataStale = $state(false);
  let loadRetryAttempt = 0;
  let loadRetryTimer: ReturnType<typeof setTimeout> | null = null;
  // When the page will try again on its own, and the seconds left, so the
  // automatic retry is a visible "Trying again in 5 s" and never a silent one.
  let loadRetryAt = $state<number | null>(null);
  let loadRetrySeconds = $state<number | null>(null);
  $effect(() => {
    const at = loadRetryAt;
    if (at === null) {
      loadRetrySeconds = null;
      return;
    }
    const tick = () => {
      loadRetrySeconds = Math.max(0, Math.ceil((at - Date.now()) / 1000));
    };
    tick();
    const interval = setInterval(tick, 1000);
    return () => clearInterval(interval);
  });
  let sessionRenewalRequired = $state(false);
  let sessionRenewalBodyKey = $state<MessageKey | undefined>(undefined);
  type DashboardFailure = NonNullable<
    StackOperationsPayload["latestFailure"]
  > & {
    kit_deployment_id: string;
    kit_deployment_name: string;
  };
  type DashboardOperations = Omit<
    StackOperationsPayload,
    "stack" | "servers" | "latestFailure" | "currentJob"
  > & {
    stack: Omit<StackOperationsPayload["stack"], "kit_deployment_id">;
    servers: DashboardServer[];
    latestFailure?: DashboardFailure | null;
    currentJob?:
      | (NonNullable<StackOperationsPayload["currentJob"]> & {
          kit_deployment_id?: string;
        })
      | null;
  };

  let operations = $state<DashboardOperations | null>(null);
  // True while `operations` is a cached snapshot that this load has not yet
  // reconfirmed. It is shown, because an instant approximate dashboard beats
  // an empty one, but it is NOT evidence: see `operationsEvidenceFresh`.
  let operationsFromCache = $state(false);
  const operationsByDeployment = new Map<string, StackOperationsPayload>();
  let operationsDeploymentKey = "";
  let canonicalServers = $state<CanonicalServer[]>([]);
  let canonicalServices = $state<CanonicalService[]>([]);
  // Quick actions on the Node cards' application cards (Restart, Stack it, …).
  const { provider: quickActions, start: startQuickActions } =
    createAppQuickActions({
      refresh: () => loadCanonicalInventoryContext(),
      services: () => canonicalServices,
    });
  let canonicalInventoryUnavailable = $state(false);
  let canonicalInventoryResolved = $state(false);
  let operationsError = $state<string | null>(null);
  // Every operations read failed because the runtime behind the API was not
  // up (a gateway 502-504): the failure state names that, not the request.
  let operationsUnreachable = $state(false);
  let assigningWorkerId = $state<string | null>(null);
  let cleaningCustodyLeaseId = $state<string | null>(null);
  let reconnectingLeaseId = $state<string | null>(null);
  // The stated result of the last Reconnect. A silent action is unusable: the
  // operator must be able to tell "probe succeeded, machine still offline"
  // apart from "nothing happened".
  type ReconnectOutcome = {
    leaseId: string;
    tone: "success" | "warning" | "error";
    title: string;
    body: string;
  };
  let reconnectOutcome = $state<ReconnectOutcome | null>(null);
  let resolvingCustodyLeaseId = $state<string | null>(null);
  let decommissionError = $state<string | null>(null);
  let retryingOperations = $state(false);

  type StackDashboardItem = KitDeployment & {
    nodes: number;
    servicesCount: number;
    created?: string;
    updated?: string;
  };

  let deployments = $state<StackDashboardItem[]>([]);
  // The owner-scoped homelab is the only dashboard identity. Its kit
  // deployments remain internal facts used to aggregate node evidence; they
  // are never a second Homelab selector.
  let homelab = $state<HomelabView | null>(null);
  // A transient homelab read failure must not turn a populated dashboard into
  // the first-run empty state. This becomes true for both a resolved homelab
  // and an authoritative 404/null response.
  let homelabResolved = $state(false);
  // Active wizard run (ledger-backed): drives the resume banner (plan D6).
  let activeWizardRun = $state<ActiveWizardRun | null>(null);
  // Stack-scoped mutation flows are available only when there is exactly one
  // deployment. Read-only inventory below always aggregates every deployment.
  let singleDeployment = $derived<StackDashboardItem | null>(
    deployments.length === 1 ? (deployments[0] ?? null) : null,
  );
  let deploymentIds = $derived(new Set(deployments.map((item) => item.id)));
  // The homelab's user-facing name: the saved Stack Identity is the one
  // naming authority (owner direction 2026-09-26); a legacy chosen homelab
  // name only fills in before an identity exists. Without either, "Your
  // homelab" is the title.
  let homelabName = $derived(
    ($stackIdentity?.savedAt && $stackIdentity.name?.trim()) ||
      chosenHomelabName(homelab?.homelab),
  );
  let homelabTitle = $derived(
    homelabResolved ? homelabName || tr("ui.homelabDashboardPage.yourHomelab") : "",
  );

  // At phone width the top bar carries the homelab's name and the screen's
  // one action, "Add server"; the page body starts with the server list.
  // Shells without that top bar (embedded) keep the title block below.
  const wideViewport = new MediaQuery("min-width: 48rem");
  let bannerHosted = $derived(pageBanner.hosted && !wideViewport.current);
  usePageBanner(() => ({
    title: homelabTitle,
    action:
      deployments.length > 0 && homelabResolved && !restoreLeads
        ? {
            label: tr("ui.homelab.newNode"),
            icon: Plus,
            onSelect: () => void goto(addServerHref()),
            testId: "add-server-button",
            anchor: "homelab-add-server",
          }
        : undefined,
  }));

  // Mutation authority comes exclusively from the canonical operations
  // readiness projection. A cached snapshot is explicitly not fresh: it may
  // describe a rollout that has since finished or failed, so every control
  // that changes server state stays disabled until this load reconfirms it.
  let operationsEvidenceFresh = $derived(
    Boolean(operations && !operationsError && !operationsFromCache),
  );
  // A failed rollout is restartable from the dashboard whatever the failed job
  // type or the readiness projection says: the backend reports can_start=false
  // for a managed stack in error and for failures whose type has no dedicated
  // retry step (for example a pinned-release dispatch error), which left Deploy
  // disabled with no way forward. Deploy starts a fresh job against the release
  // pinned now; the backend still rejects it while a job is in flight. Destroy
  // failures are cleanup, not rollout, and stay out.
  let failedRolloutRestartable = $derived.by(() => {
    if (!operationsEvidenceFresh || showRuntimeProgress) return false;
    const failure = operations?.latestFailure;
    if (!failure) return false;
    const type = (failure.type ?? "").trim().toLowerCase();
    return type !== "destroy" && type !== "decommission";
  });
  let canRollout = $derived(
    operationsEvidenceFresh &&
      (operations?.readiness?.can_start === true || failedRolloutRestartable),
  );

  let operationServers = $derived<DashboardServer[]>(operations?.servers ?? []);
  let operationDashboardServers = $derived(
    operationServers.filter(isDashboardServer),
  );
  let dashboardServers = $derived.by<DashboardServer[]>(() => {
    if (canonicalInventoryUnavailable || !canonicalInventoryResolved) {
      return operationDashboardServers;
    }
    const ids = new Set(canonicalServers.map((server) => server.id));
    return operationDashboardServers.filter(
      (server) => ids.has(server.id) || ids.has(server.agent_id || ""),
    );
  });
  let dashboardServiceCount = $derived(
    !canonicalInventoryUnavailable && canonicalInventoryResolved
      ? canonicalServices.length
      : (operations?.services.length ?? 0),
  );
  let dashboardRunningServiceCount = $derived(
    !canonicalInventoryUnavailable && canonicalInventoryResolved
      ? canonicalServices.filter(
          (service) => serviceState(service).tone === "ok",
        ).length
      : (operations?.kpis.running_services ?? 0),
  );
  let canonicalOnlyServers = $derived.by<CanonicalServer[]>(() => {
    if (canonicalInventoryUnavailable || !canonicalInventoryResolved) {
      return [];
    }
    const telemetryIDs = new Set(
      operationDashboardServers.flatMap((server) => [
        server.id,
        server.agent_id || "",
      ]),
    );
    return canonicalServers.filter(
      (server) =>
        !telemetryIDs.has(server.id) &&
        (!server.kit_deployment_id ||
          deploymentIds.has(server.kit_deployment_id)),
    );
  });
  let canonicalInventoryAuthoritative = $derived(
    canonicalInventoryResolved && !canonicalInventoryUnavailable,
  );
  let dashboardServerCount = $derived(
    canonicalInventoryAuthoritative
      ? canonicalServers.length
      : (operations?.kpis.registered_servers ?? 0),
  );
  let dashboardConnectedServerCount = $derived(
    canonicalInventoryAuthoritative
      ? canonicalServers.filter(
          (server) =>
            server.connection.state.trim().toLowerCase() === "connected",
        ).length
      : (operations?.readiness.connected_servers ?? 0),
  );
  let dashboardHealthyServerCount = $derived(
    canonicalInventoryAuthoritative
      ? canonicalServers.filter(
          (server) => server.health.state.trim().toLowerCase() === "healthy",
        ).length
      : (operations?.kpis.healthy_servers ?? 0),
  );

  // An empty service list on a healthy, connected server is a fact about the
  // host, and the operator can only act on it once the dashboard says which
  // of the two service sources produced nothing. "No runtime services
  // reported" alone reads like a broken dashboard.
  let servicesEmptyReason = $derived.by<string>(() => {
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
  });
  let custodyLeases = $derived<StackCustodyLease[]>(
    operations?.custodyLeases ?? [],
  );
  let failedCleanupAction = $derived(
    cleanupActionForFailure(custodyLeases, operations?.latestFailure?.lease_id),
  );
  let hasServerInventory = $derived(
    Boolean(
      operations &&
      (dashboardServers.length > 0 ||
        canonicalOnlyServers.length > 0 ||
        dashboardServiceCount > 0),
    ),
  );

  let currentRuntimePhase = $derived(
    operations?.runtimeLifecycle?.phases.find(
      (phase) => phase.id === operations?.runtimeLifecycle?.current_phase,
    ),
  );
  // The running step in the person's language; the server's own message is
  // English and technical.
  let rolloutStep = $derived(
    jobStepLabel(operations?.runtimeLifecycle?.current_phase) ??
      jobStepLabel(operations?.currentJob?.step),
  );
  // Only render the rollout progress card while a rollout is genuinely
  // active. A failed or completed job must not leave a dead progress card
  // above the server inventory.
  let showRuntimeProgress = $derived.by(() => {
    const jobState = operations?.currentJob?.state;
    if (jobState) return ["pending", "running"].includes(jobState);
    return ["pending", "running"].includes(currentRuntimePhase?.status ?? "");
  });
  function isManagedDeployment(deployment: StackDashboardItem): boolean {
    return (
      deployment.server_provisioning_mode === "kombify-cloud" ||
      deployment.server_mode === "monthly-runtime" ||
      deployment.runtime_lane === "monthly-runtime" ||
      Boolean(deployment.lease_id)
    );
  }
  // Bringing a managed home back whose server is gone. Homelab knows which
  // homes that concerns; a link names one, and that one always gets an answer.
  let askedRestoreId = $derived(page.url.searchParams.get("restore") ?? "");
  let restorableDeployments = $derived(
    deployments.filter(
      (deployment) =>
        isManagedDeployment(deployment) ||
        deployment.stackkit_id === "modern-homelab" ||
        deployment.id === askedRestoreId,
    ),
  );
  let restoreStates = $state<Record<string, string>>({});
  // Its one action stands alone: another server is not the next step then.
  let restoreLeads = $derived(
    Object.values(restoreStates).some((state) =>
      ["offer", "running"].includes(state),
    ),
  );
  // While a home comes back, its restore tells the story of the rollout, its
  // failure and the old server's removal. Nothing else on the page repeats it.
  let restoreCoversRollout = $derived.by(() => {
    const id =
      (showRuntimeProgress ? operations?.currentJob?.kit_deployment_id : "") ||
      operations?.latestFailure?.kit_deployment_id ||
      singleDeployment?.id;
    return Boolean(id && restoreStates[id] === "running");
  });
  function rolloutFailedAt(deploymentId: string): string | null {
    const failure = operations?.latestFailure;
    if (failure?.kit_deployment_id !== deploymentId || showRuntimeProgress) {
      return null;
    }
    const type = failure.type.trim().toLowerCase();
    if (type === "destroy" || type === "decommission") return null;
    return failure.updated_at ?? failure.created_at ?? null;
  }
  // The home whose own server has checked in and still waits for its first
  // rollout. Each home answers for itself, so a second home can start too.
  let reviewStartDeployment = $derived.by<StackDashboardItem | null>(() => {
    if (!operations || !operationsEvidenceFresh) return null;
    if (singleDeployment) {
      return operations.readiness?.review_required &&
        operations.readiness.can_start === true &&
        !isManagedDeployment(singleDeployment)
        ? singleDeployment
        : null;
    }
    return (
      deployments.find((deployment) => {
        const readiness = operationsByDeployment.get(deployment.id)?.readiness;
        return (
          !isManagedDeployment(deployment) &&
          readiness?.review_required === true &&
          readiness.can_start === true
        );
      }) ?? null
    );
  });

  // Auto-refresh the operations evidence (see the polling effect below)
  let refreshInterval: ReturnType<typeof setInterval> | null = null;
  let refreshInFlight = false;

  function withTimeout<T>(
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

  function normalizeStackDashboardItem(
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
  function aggregateStatus(values: Array<string | undefined | null>): string {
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

  function uniqueMessages(values: Array<string | undefined>): string {
    return Array.from(
      new Set(values.map((value) => value?.trim()).filter(Boolean)),
    ).join(" · ");
  }

  function homelabStackProjection(
    currentDeployments: StackDashboardItem[],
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

  function aggregateOperations(
    snapshots: Array<{
      deployment: StackDashboardItem;
      payload: StackOperationsPayload;
    }>,
  ): DashboardOperations {
    const servers = snapshots.flatMap(({ deployment, payload }) =>
      payload.servers.map((server) => ({
        ...server,
        kit_deployment_id: deployment.id,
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
      stack: homelabStackProjection(deployments),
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
          snapshots.length === 1 &&
          readinessValues[0]?.review_required === true,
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

  function activeJobAcross(
    snapshots: Array<{
      deployment: StackDashboardItem;
      payload: StackOperationsPayload;
    }>,
  ): DashboardOperations["currentJob"] {
    if (snapshots.length === 1) {
      const job = snapshots[0]!.payload.currentJob;
      return job ? { ...job, kit_deployment_id: snapshots[0]!.deployment.id } : null;
    }
    for (const { deployment, payload } of snapshots) {
      const job = payload.currentJob;
      if (job && ["pending", "running"].includes(job.state)) {
        return { ...job, kit_deployment_id: deployment.id };
      }
    }
    return null;
  }

  // Reads overlap: a load, the timer and an action can each have one on its
  // way. An answer is shown only while nothing asked for later is shown yet.
  let operationsReadsStarted = 0;
  let operationsReadShown = 0;
  let inventoryReadsStarted = 0;
  let inventoryReadShown = 0;

  async function loadOperationsContext(
    currentDeployments: StackDashboardItem[],
  ) {
    const read = ++operationsReadsStarted;
    if (currentDeployments.length === 0) {
      operations = null;
      operationsFromCache = false;
      operationsByDeployment.clear();
      operationsDeploymentKey = "";
      operationsError = null;
      return;
    }
    const nextDeploymentKey = currentDeployments
      .map((deployment) => deployment.id)
      .sort()
      .join("\u0000");
    if (operationsDeploymentKey !== nextDeploymentKey) {
      // A different set of deployments invalidates the aggregate, cached or
      // not: keeping it would attribute one homelab's servers to another.
      // This is also what discards a cached snapshot whose deployment set no
      // longer matches, since the seed restores that key alongside it.
      operations = null;
      operationsFromCache = false;
      operationsDeploymentKey = nextDeploymentKey;
    }
    const currentDeploymentIds = new Set(
      currentDeployments.map((deployment) => deployment.id),
    );
    for (const deploymentId of operationsByDeployment.keys()) {
      if (!currentDeploymentIds.has(deploymentId)) {
        operationsByDeployment.delete(deploymentId);
      }
    }
    const results = await Promise.allSettled(
      currentDeployments.map(async (deployment) => ({
        deployment,
        payload: await getStackOperations(deployment.id),
      })),
    );
    if (
      read < operationsReadShown ||
      operationsDeploymentKey !== nextDeploymentKey
    ) {
      return;
    }
    for (const result of results) {
      if (result.status === "fulfilled") {
        operationsByDeployment.set(
          result.value.deployment.id,
          result.value.payload,
        );
      }
    }
    const snapshots = currentDeployments.flatMap((deployment) => {
      const payload = operationsByDeployment.get(deployment.id);
      return payload ? [{ deployment, payload }] : [];
    });
    if (snapshots.length === 0) {
      const failures = results.flatMap((result) =>
        result.status === "rejected" ? [parseApiError(result.reason)] : [],
      );
      const messages = failures.map((failure) => failure.message);
      operationsUnreachable =
        failures.length > 0 &&
        failures.every((failure) => failure.code === "upstream_unavailable");
      operationsError =
        uniqueMessages(messages) ||
        tr("ui.homelabDashboardPage.operationsDataIsNotAvailable");
      return;
    }
    operationsReadShown = read;
    operations = aggregateOperations(snapshots);
    operationsFromCache = false;
    writeSectionCache(CACHE_OPERATIONS, {
      deploymentKey: nextDeploymentKey,
      operations,
    });
    const rejected = results.filter(
      (result): result is PromiseRejectedResult => result.status === "rejected",
    );
    operationsUnreachable = false;
    operationsError =
      rejected.length > 0
        ? trn("ui.homelab.operationsNotLoaded", rejected.length)
        : null;
  }

  /** Servers and services need nothing from another read: they can start first. */
  function readCanonicalInventory() {
    return {
      read: ++inventoryReadsStarted,
      results: Promise.allSettled([
        listCanonicalServers(),
        listCanonicalServices(),
      ]),
    };
  }

  async function loadCanonicalInventoryContext(
    started?: ReturnType<typeof readCanonicalInventory> | null,
  ) {
    if (deployments.length === 0) {
      // No read that is already on its way may fill the empty homelab.
      inventoryReadShown = inventoryReadsStarted + 1;
      canonicalServers = [];
      canonicalServices = [];
      canonicalInventoryUnavailable = false;
      canonicalInventoryResolved = false;
      return;
    }
    const { read, results } = started ?? readCanonicalInventory();
    const [serverResult, serviceResult] = await results;
    if (read < inventoryReadShown) return;
    inventoryReadShown = read;
    canonicalInventoryUnavailable =
      serverResult.status === "rejected" || serviceResult.status === "rejected";
    canonicalInventoryResolved = !canonicalInventoryUnavailable;
    if (serverResult.status === "fulfilled") {
      canonicalServers = serverResult.value.filter(isCurrentCanonicalServer);
    }
    if (serviceResult.status === "fulfilled") {
      if (serverResult.status === "fulfilled") {
        const currentServerIds = new Set(
          canonicalServers.map((server) => server.id),
        );
        canonicalServices = serviceResult.value.filter(
          (service) =>
            service.target_kind !== "server" ||
            (typeof service.server_id === "string" &&
              service.server_id.length > 0 &&
              currentServerIds.has(service.server_id)),
        );
      } else {
        canonicalServices = serviceResult.value;
      }
    }
  }

  // Structured guidance for the operations surface: prefer the already-plumbed
  // per-stack failure the backend surfaces; otherwise a degraded "not yet
  // available" state. Both render through GuidancePanel with a retry action.
  let latestFailureDeployment = $derived.by(() => {
    const failure = operations?.latestFailure;
    if (!failure) return null;
    return (
      deployments.find(
        (deployment) => deployment.id === failure.kit_deployment_id,
      ) ?? null
    );
  });
  let latestFailureOutcome = $derived(
    operations?.latestFailure
      ? outcomeFromLatestFailure(operations.latestFailure, {
          serverProvisioningMode:
            latestFailureDeployment?.server_provisioning_mode,
          connectedServers: operations?.readiness?.connected_servers,
        })
      : null,
  );

  // A failed rollout that can restart on its existing server makes that restart
  // the Node card's primary action: the prominent Deploy button cannot work
  // there (the backend never reports can_start for a stack in error). Offered
  // only on fresh evidence and while no job runs, from the same authority that
  // decides whether the failure callout shows its restart step.
  let failureRetryLabel = $derived.by(() => {
    const failure = operations?.latestFailure;
    if (!failure || !operationsEvidenceFresh || showRuntimeProgress) {
      return null;
    }
    if (retryDispatchForFailure(failure) === null) return null;
    return (
      latestFailureOutcome?.userGuidance?.nextSteps.find(
        (step) => step.kind === "retry",
      )?.label ?? null
    );
  });

  // Destroy/decommission history is not the default dashboard state. Keep the
  // panel only while cleanup is still possible (matching custody) or the
  // fleet is empty of Nodes and still holding leases.
  let showLatestFailurePanel = $derived.by(() => {
    const failure = operations?.latestFailure;
    if (!failure || !latestFailureOutcome) return false;
    const type = (failure.type || "").trim().toLowerCase();
    if (type !== "destroy" && type !== "decommission") {
      return true;
    }
    if (failedCleanupAction) return true;
    const liveNodes = dashboardServers.length + canonicalOnlyServers.length;
    return liveNodes === 0 && custodyLeases.length > 0;
  });

  // What kombify Cloud's Companion is told about this page while it is
  // embedded: where the rollout stands and the ids of the failure or running
  // job on screen. Ids and codes only. The subject is the deployment when the
  // homelab has exactly one, so it is never a guess between several.
  let viewContext = $derived.by<ViewContextDetails | null>(() => {
    if (!homelabResolved) return null;
    const job = showRuntimeProgress ? operations?.currentJob : null;
    const failure =
      !job && showLatestFailurePanel ? operations?.latestFailure : null;
    const facts: NonNullable<ViewContextDetails["facts"]> = {
      homelabId: homelab?.homelab?.id,
      serviceId: detailServiceId,
    };
    let state = deployments.length > 0 ? "ready" : undefined;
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
      stackId && deployments.length === 1 && deployments[0]!.id === stackId
        ? deployments[0]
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
  });
  useViewContextOverlay(() => viewContext);

  // A StackKit rollout runs on exactly one server, so its failure and its
  // progress belong on that Node's card. Null keeps them as a page-level
  // notice under the health strip (e.g. before any Node is registered).
  // The backend already resolved the target (T1-T4 in stack_operations.go);
  // this only maps it onto the rendered cards. While any Node exists the
  // failure is never a page-level banner: an unmatched target falls back to
  // its deployment's Node, then to the first Node. The compact page notice
  // remains only when there is no Node at all.
  let failureServer = $derived.by(() => {
    if (!showLatestFailurePanel || !latestFailureOutcome) return null;
    const failure = operations?.latestFailure;
    const direct = serverForOperationTarget(failure, dashboardServers);
    if (direct) return direct;
    return (
      dashboardServers.find(
        (server) => server.kit_deployment_id === failure?.kit_deployment_id,
      ) ??
      dashboardServers[0] ??
      null
    );
  });
  let runtimeJobServer = $derived(
    showRuntimeProgress
      ? serverForOperationTarget(
          {
            ...operations?.currentJob,
            kit_deployment_id:
              operations?.currentJob?.kit_deployment_id ||
              (deployments.length === 1 ? deployments[0]!.id : undefined),
          },
          dashboardServers,
        )
      : null,
  );
  function isSameServer(
    left: DashboardServer | null,
    right: DashboardServer,
  ): boolean {
    return Boolean(
      left &&
      left.id === right.id &&
      left.kit_deployment_id === right.kit_deployment_id,
    );
  }
  // The card already shows its own last outcome; do not repeat the same
  // failure under it.
  function nodeShowsFailure(server: DashboardServer): boolean {
    if (!isSameServer(failureServer, server)) return false;
    const own = actionableServerOutcome(
      server,
      canonicalServerFor(server, canonicalServers),
    );
    return !own || own.reasonCode !== latestFailureOutcome?.reasonCode;
  }

  // Last-operation failures belong in job history and on the Node/service
  // cards that actually failed. The homepage must not keep a degraded badge
  // after the failure panel is hidden (stale destroy still leaves stack
  // readiness as error/degraded).
  let showHomepageReadinessLine = $derived.by(() => {
    if (!operations?.readiness || showLatestFailurePanel) return false;
    if (operations.latestFailure) return false;
    const status = (operations.readiness.status || "").trim().toLowerCase();
    return !["error", "failed", "degraded"].includes(status);
  });

  // The API's readiness message is English log text. The page says the next
  // step in the reader's language, and says nothing when there is none.
  let homepageReadinessText = $derived.by(() => {
    const status = (operations?.readiness?.status || "").trim().toLowerCase();
    switch (status) {
      case "waiting_for_servers":
        return tr("ui.homelab.readinessConnectServers");
      case "waiting_for_server":
        // The server counts right below read the inventory, which can already
        // show a connected server that is not assigned to this deployment.
        return dashboardConnectedServerCount > 0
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
        return operations?.readiness?.can_start
          ? tr("ui.homelab.readinessReview")
          : "";
      default:
        return "";
    }
  });

  // Homelab sends this deletion again by itself, so the owner gets no button.
  let deletionRetriesByItself = $derived(
    isProviderDeletionPending(
      `${operations?.latestFailure?.message ?? ""} ${operations?.latestFailure?.error ?? ""}`,
    ),
  );

  // One-line header for the collapsed failure panel below the server list.
  let latestFailureSummary = $derived.by(() => {
    const failure = operations?.latestFailure;
    if (!failure) return "";
    // The step it stopped at, else the kind of error; the server's own text
    // stands in the details.
    const detail =
      jobStepLabel(failure.step) ??
      latestFailureOutcome?.userGuidance?.title ??
      failure.job_id;
    if (deletionRetriesByItself) {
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
      latestFailureDeployment?.server_provisioning_mode === "connect-remote" &&
      (operations?.readiness?.connected_servers ?? 0) > 0 &&
      (type === "provision" || type === "deploy")
    ) {
      return tr("ui.homelab.preparationFailed", { detail });
    }
    return tr("ui.homelab.latestFailed", { detail });
  });

  let operationsUnavailableOutcome = $derived.by<ServerOutcome | null>(() => {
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
            nextSteps: [{ id: "ops-retry", label: tr("ui.homelabDashboardPage.retry"), kind: "retry" }],
          }
        : {
        title: tr("ui.homelabDashboardPage.operationsDataIsNotAvailable2"),
        body: operationsError,
        nextSteps: [{ id: "ops-retry", label: tr("ui.homelabDashboardPage.retry"), kind: "retry" }],
      },
    };
  });

  async function runKeyedStackAction<Result>(
    stackId: string,
    action: StackIdempotentAction,
    dispatch: (key: string) => Promise<Result>,
  ) {
    const attempt = getOrCreateStackActionIdempotency(
      window.sessionStorage,
      stackId,
      action,
    );
    try {
      const result = await dispatch(attempt.key);
      settleStackActionIdempotency(window.sessionStorage, attempt, {
        status: 202,
      });
      return result;
    } catch (cause) {
      const parsed = parseApiError(cause);
      settleStackActionIdempotency(window.sessionStorage, attempt, parsed);
      throw cause;
    }
  }

  function retryDispatchForFailure(failure: DashboardFailure) {
    const deployment = deployments.find(
      (item) => item.id === failure.kit_deployment_id,
    );
    return retryDispatchFor(failure, {
      modern: deployment ? isModernDeployment(deployment) : false,
    });
  }

  async function retryOperations() {
    if (retryingOperations) return;
    retryingOperations = true;
    error = null;
    try {
      const failure = operations?.latestFailure;
      if (failure) {
        const targetDeployment = deployments.find(
          (deployment) => deployment.id === failure.kit_deployment_id,
        );
        if (!targetDeployment) {
          throw new Error(
            tr("ui.homelabDashboardPage.theFailedStackkitDeploymentIs"),
          );
        }
        // Same authority the guidance panel uses to decide whether to offer
        // the retry step at all, so a rendered button always has a call.
        const dispatch = retryDispatchForFailure(failure);
        const result =
          dispatch?.kind === "rollout"
            ? await retryStackRollout(targetDeployment.id, {
                source_job_id: dispatch.sourceJobId,
                ...(dispatch.leaseId ? { lease_id: dispatch.leaseId } : {}),
              })
            : dispatch?.kind === "provision"
              ? await runKeyedStackAction(
                  targetDeployment.id,
                  "provision",
                  (key) => provisionStack(targetDeployment.id, key),
                )
              : dispatch?.kind === "deploy"
                ? await runKeyedStackAction(
                    targetDeployment.id,
                    "deploy",
                    (key) => deployStack(targetDeployment.id, key),
                  )
                : dispatch?.kind === "remote_enrollment"
                  ? await resumeRemoteEnrollment(targetDeployment.id, {
                      pairing_job_id: failure.job_id,
                    })
                  : null;
        if (!result) {
          throw new Error(
            tr("ui.homelabDashboardPage.thisFailedRunCannotBe"),
          );
        }
        const params = new URLSearchParams();
        params.set("name", targetDeployment.name);
        params.set("stack_id", targetDeployment.id);
        if (dispatch?.kind === "remote_enrollment") {
          const pairingJobId =
            ("pairing_job_id" in result &&
              typeof result.pairing_job_id === "string" &&
              result.pairing_job_id.trim()) ||
            failure.job_id;
          if (pairingJobId) params.set("pairing_job_id", pairingJobId);
        } else if ("job_id" in result && result.job_id) {
          params.set("job_id", result.job_id);
        }
        // With a server already connected, the failed one was an addition.
        const addedServer =
          dispatch?.kind === "remote_enrollment" &&
          (operations?.readiness?.connected_servers ?? 0) > 0;
        params.set("operation", addedServer ? "add-server" : "stack");
        await goto(`/stacks/creating?${params.toString()}`);
        return;
      }
      await loadOperationsContext(deployments);
    } catch (err) {
      const parsed = parseApiError(err);
      error = tr("ui.homelab.retryFailed", { message: parsed.message });
    } finally {
      retryingOperations = false;
    }
  }

  async function refreshDashboardContext() {
    if (refreshInFlight) return;
    refreshInFlight = true;
    try {
      // The canonical operations projection is mutation authority; each read
      // settles on its own so one outage never keeps another section stale.
      await Promise.allSettled([
        loadOperationsContext(deployments),
        loadCanonicalInventoryContext(),
        getActiveWizardRun()
          .then((run) => {
            activeWizardRun = run;
          })
          .catch(() => {}),
      ]);
    } finally {
      refreshInFlight = false;
    }
  }

  $effect(() => {
    // Keep operations fresh for every deployment. An active wizard run keeps
    // the timer alive too: the banner must update while the first deployment
    // has no stack row yet.
    if (deployments.length > 0 || activeWizardRun) {
      // A rollout started elsewhere (API, Companion agent) is queued or
      // running: follow it closely, one overlap-guarded refresh at a time.
      // Otherwise the slow cadence applies. A hidden tab never polls; it
      // re-reads once when it becomes visible again (below).
      const period = showRuntimeProgress ? 5_000 : 15_000;
      refreshInterval = setInterval(() => {
        if (document.visibilityState === "hidden") return;
        void refreshDashboardContext();
      }, period);
    }

    return () => {
      if (refreshInterval) {
        clearInterval(refreshInterval);
        refreshInterval = null;
      }
    };
  });

  // Something outside this page can start or change a rollout (the embedding
  // portal, another tab). Re-read at once instead of waiting for the next poll:
  // when the host asks, and when this tab becomes visible again. The refresh
  // guards itself against overlap.
  $effect(() => {
    const refreshNow = () => {
      if (!loading) void refreshDashboardContext();
    };
    // The refresh re-reads the deployments this page already knows. A first
    // deployment created outside the page only shows up through the full load.
    const stopHostRefresh = onHostRefresh(() => {
      if (loading) return;
      if (deployments.length === 0) void load();
      else void refreshDashboardContext();
    });
    const onVisibility = () => {
      if (document.visibilityState === "visible") refreshNow();
    };
    document.addEventListener("visibilitychange", onVisibility);
    return () => {
      stopHostRefresh();
      document.removeEventListener("visibilitychange", onVisibility);
    };
  });

  function isTenantContextDenial(reason: unknown): boolean {
    const parsed = parseApiError(reason);
    if (!parsed.isForbidden) return false;
    const details = parsed.details as
      { error_code?: unknown; reason_code?: unknown } | undefined;
    return (
      details?.error_code === "tenant_context_required" ||
      details?.reason_code === "tenant_context_missing"
    );
  }

  async function load() {
    if (loadRetryTimer) {
      clearTimeout(loadRetryTimer);
      loadRetryTimer = null;
    }
    loadRetryAt = null;
    loading = true;
    error = null;
    sessionRenewalRequired = false;
    sessionRenewalBodyKey = undefined;

    try {
      const timeoutMs = 8_000;
      const homelabPromise = withTimeout(getHomelab(), timeoutMs, "homelab");
      const activeRunPromise = withTimeout(
        getActiveWizardRun(),
        timeoutMs,
        "active wizard run",
      );
      // Only a homelab known to have no deployment has no inventory to show.
      const inventory =
        deployments.length > 0 || !homelabResolved
          ? readCanonicalInventory()
          : null;
      // What needs the homelab starts with its last known deployments, or
      // with its answer, and again only when the answer names others.
      let sections: Promise<unknown> | null = null;
      let sectionsFor = "";
      const startSections = () => {
        const key = JSON.stringify([
          deployments.map((deployment) => deployment.id).sort(),
          homelab?.homelab?.identity_authority?.kit_deployment_id ?? "",
        ]);
        if (sections && sectionsFor === key) return sections;
        sectionsFor = key;
        if (deployments.length > 0) void loadPeopleAndDevices();
        sections = Promise.all([
          loadOperationsContext(deployments).finally(() => {
            operationsResolved = true;
          }),
          loadCanonicalInventoryContext(inventory),
        ]);
        return sections;
      };
      if (homelabResolved && deployments.length > 0) void startSections();

      // Publish each section the moment ITS request settles, so a fast list
      // is on screen while a slow one is still travelling. The awaited
      // allSettled below only drives the SHARED auth decision.
      void homelabPromise.then(
        (value) => {
          homelabResolved = true;
          homelab = value;
          deployments = (value?.kit_deployments ?? []).map(
            normalizeStackDashboardItem,
          );
          writeSectionCache(CACHE_HOMELAB, value);
          void startSections();
        },
        () => {},
      );

      const [homelabRes, activeRunRes] = await Promise.allSettled([
        homelabPromise,
        activeRunPromise,
      ]);

      // The loaders share one credential path; recover the session once
      // instead of surfacing several copies of the same auth failure.
      const rejections = [homelabRes, activeRunRes].filter(
        (result): result is PromiseRejectedResult =>
          result.status === "rejected",
      );
      const authFailure = rejections.find(
        (result) => parseApiError(result.reason).isAuthError,
      );
      if (authFailure) {
        const outcome = await authHandler.handleUnauthorized(
          () => load(),
          undefined,
          authFailure.reason,
        );
        if (outcome === "reauth_required") sessionRenewalRequired = true;
        return;
      }
      const tenantDenied = rejections.find((result) =>
        isTenantContextDenial(result.reason),
      );
      if (tenantDenied) {
        sessionRenewalRequired = true;
        sessionRenewalBodyKey = "sessionRenewal.tenantContextMissing";
        return;
      }

      dataStale = false;
      if (homelabRes.status === "rejected") {
        const parsed = parseApiError(homelabRes.reason);
        if (homelabResolved) {
          dataStale = true;
        } else if (!error) {
          error = parsed.message;
        }
        // Keep the last owner-scoped homelab and its deployment IDs while a
        // refresh is unavailable. Clearing them would erase the aggregated
        // telemetry and falsely render the first-run empty state on a 429.
        if (!homelabResolved) {
          homelab = null;
          deployments = [];
        }
      }
      // success already published above
      // Same for the run banner: absent or unreadable simply means no banner.
      activeWizardRun =
        activeRunRes.status === "fulfilled" ? activeRunRes.value : null;

      // Without a homelab answer the last known deployments are still read.
      await startSections();
    } catch (err) {
      if (isCancelledRequestError(err)) return;
      const parsed = parseApiError(err);

      // Handle auth errors with the global handler
      if (parsed.isAuthError) {
        const outcome = await authHandler.handleUnauthorized(
          () => load(),
          undefined,
          err,
        );
        if (outcome === "reauth_required") sessionRenewalRequired = true;
        return;
      }

      error = parsed.message;
    } finally {
      loading = false;
      // A failed or stale load retries itself with backoff. Without this a
      // first load that lands in a deploy-cutover window left an empty page
      // forever: the 15 s refresh timer only arms once data exists.
      if (error || dataStale) {
        scheduleLoadRetry();
      } else {
        loadRetryAttempt = 0;
      }
    }
  }

  function scheduleLoadRetry() {
    if (loadRetryTimer) return;
    const delayMs = Math.min(5_000 * 2 ** loadRetryAttempt, 30_000);
    loadRetryAttempt += 1;
    loadRetryAt = Date.now() + delayMs;
    loadRetryTimer = setTimeout(() => {
      loadRetryTimer = null;
      void load();
    }, delayMs);
  }

  onMount(startQuickActions);

  onMount(() => {
    // Paint what we last saw before the network is even asked. Cached values
    // are a render accelerator, never an authority: load() revalidates them
    // immediately and overwrites whatever came back.
    const cachedHomelab = readSectionCache<typeof homelab>(CACHE_HOMELAB);
    if (cachedHomelab) {
      homelab = cachedHomelab;
      deployments = (cachedHomelab?.kit_deployments ?? []).map(
        normalizeStackDashboardItem,
      );
      // Without this the cache was invisible: the sections stayed behind
      // their "not resolved yet" gate and the skeleton covered the very
      // content that had just been restored.
      homelabResolved = true;
    }
    const cachedOperations = readSectionCache<{
      deploymentKey: string;
      operations: DashboardOperations;
    }>(CACHE_OPERATIONS);
    if (cachedOperations?.operations && deployments.length > 0) {
      operations = cachedOperations.operations;
      operationsDeploymentKey = cachedOperations.deploymentKey;
      operationsFromCache = true;
    }

    load();
    syncServiceSheetFromLocation();
    window.addEventListener("popstate", syncServiceSheetFromLocation);

    return () => {
      window.removeEventListener("popstate", syncServiceSheetFromLocation);
      if (loadRetryTimer) {
        clearTimeout(loadRetryTimer);
        loadRetryTimer = null;
      }
      loadRetryAt = null;
    };
  });

  async function assignWorkerToDeployment(
    kitDeploymentId: string | undefined,
    workerId: string,
  ) {
    if (!kitDeploymentId || !operationsEvidenceFresh) return;
    assigningWorkerId = workerId;
    error = null;
    try {
      await assignStackWorker(kitDeploymentId, workerId);
      await load();
    } catch (err) {
      const parsed = parseApiError(err);
      error = parsed.message;
    } finally {
      assigningWorkerId = null;
    }
  }

  let rolloutLoading = $state(false);

  async function startRollout(deploymentId = singleDeployment?.id) {
    const deployment = deployments.find((item) => item.id === deploymentId);
    if (!deployment) return;
    if (!canRollout && deployment.id !== reviewStartDeployment?.id) {
      error =
        operationsError ||
        operations?.readiness?.message ||
        tr("ui.homelabDashboardPage.rolloutReadinessIsUnavailableRefresh");
      return;
    }

    rolloutLoading = true;
    error = null;

    try {
      const result = await runKeyedStackAction(deployment.id, "deploy", (key) =>
        deployStack(deployment.id, key),
      );

      // Success - navigate to rollout status page
      goto(
        `/stacks/creating?name=${encodeURIComponent(deployment.name)}&stack_id=${encodeURIComponent(
          deployment.id,
        )}${result.job_id ? `&job_id=${encodeURIComponent(result.job_id)}` : ""}&phase=rollout`,
      );
    } catch (err) {
      const parsed = parseApiError(err);
      error = tr("ui.homelab.rolloutFailed", { message: parsed.message });
    } finally {
      rolloutLoading = false;
    }
  }

  function canReconnectManagedRuntime(server: StackOperationServer): boolean {
    if (!server.lease_id || !isManagedRuntimeServer(server)) return false;
    return ["stalled", "pending", "stale", "offline", "error"].includes(
      server.health.state,
    );
  }

  // Reconnect re-runs the provider enrollment probe for a managed runtime. It
  // cannot restart the Guard agent on the machine, so a probe that succeeds
  // while the server stays offline is a normal — and previously invisible —
  // result: the button spun, the page reloaded, and the card looked identical.
  // Every path below therefore ends in a stated outcome.
  async function reconnectManagedRuntime(leaseId: string | undefined) {
    const normalizedLeaseId = leaseId?.trim();
    if (!normalizedLeaseId) return;

    reconnectingLeaseId = normalizedLeaseId;
    reconnectOutcome = null;
    decommissionError = null;
    error = null;
    try {
      const status = await reconnectMonthlyRuntime(normalizedLeaseId);
      await load();
      reconnectOutcome = describeReconnectResult(normalizedLeaseId, status);
    } catch (err) {
      const parsed = parseApiError(err);
      reconnectOutcome = {
        leaseId: normalizedLeaseId,
        tone: "error",
        title: tr("ui.homelabDashboardPage.reconnectFailed"),
        body:
          parsed.message ||
          tr("ui.homelabDashboardPage.theRuntimeProbeReturnedNo"),
      };
    } finally {
      reconnectingLeaseId = null;
    }
  }

  // describeReconnectResult reports what the probe actually established. It
  // never claims the server is back: that claim belongs to the reloaded
  // readiness projection, which is the only heartbeat evidence there is.
  function describeReconnectResult(
    leaseId: string,
    status: MonthlyRuntimeStatus,
  ): ReconnectOutcome {
    const server = (operations?.servers ?? []).find(
      (candidate) => candidate.lease_id === leaseId,
    );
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

  async function decommissionCustodyLease(leaseId: string | undefined) {
    const normalizedLeaseId = leaseId?.trim();
    if (!normalizedLeaseId) return;

    cleaningCustodyLeaseId = normalizedLeaseId;
    decommissionError = null;
    error = null;
    try {
      await decommissionMonthlyRuntime(normalizedLeaseId);
      await load();
    } catch (err) {
      const parsed = parseApiError(err);
      decommissionError = parsed.message || tr("ui.homelabDashboardPage.decommissionFailed");
    } finally {
      cleaningCustodyLeaseId = null;
    }
  }

  async function resolveCustodyLease(lease: StackCustodyLease) {
    if (resolvingCustodyLeaseId) return;
    const confirmed = await confirmInApp({
      title: tr("ui.homelabDashboardPage.resolveStaleCustodyRecord"),
      message:
        tr("ui.homelabDashboardPage.confirmThatTheProviderResource"),
      confirmText: tr("ui.homelabDashboardPage.resolveRecord"),
      tone: "warning",
    });
    if (!confirmed) return;

    resolvingCustodyLeaseId = lease.lease_id;
    decommissionError = null;
    error = null;
    try {
      await resolveMonthlyRuntimeCustody(lease.lease_id);
      await load();
    } catch (err) {
      const parsed = parseApiError(err);
      decommissionError =
        parsed.code === "upstream_unavailable"
          ? tr("ui.homelabDashboardPage.custodyRecordUnchangedTheHomelab")
          : parsed.message || tr("ui.homelabDashboardPage.custodyResolutionFailed");
    } finally {
      resolvingCustodyLeaseId = null;
    }
  }

  async function retryDestroyCleanup() {
    const selection = failedCleanupAction;
    if (!selection) {
      decommissionError =
        tr("ui.homelabDashboardPage.theFailedCleanupIsNot");
      return;
    }
    if (selection.action === "resolve_custody") {
      await resolveCustodyLease(selection.lease);
      return;
    }
    await decommissionCustodyLease(selection.lease.lease_id);
  }

  function statusKind(status: string): string {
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
  function serverDetailsHref(
    serverId: string,
    kitDeploymentId = singleDeployment?.id,
  ): string {
    return (
      serverDetailHref({ serverId, deploymentId: kitDeploymentId }) ?? "#"
    );
  }

  /**
   * Each tile links to the surface that actually reports its number: the
   * server list above for server counts, Monitoring's live section for
   * health, its alerts section for alerts, the services page for services.
   */
  function tileHref(tile: "servers" | "health" | "services" | "alerts"): string {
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

  function servicesHref(tab = "services"): string {
    return `/services?tab=${encodeURIComponent(tab)}`;
  }

  function addServerHref(): string {
    return creationHref("add-server", { deploymentId: singleDeployment?.id });
  }

  // The "+" behind each Strata figure: the quickest way from the overview to
  // the form that grows it.
  let strataQuickActions = $derived.by(
    (): Partial<Record<"servers" | "services" | "devices", QuickAction[]>> | undefined => {
      if (deployments.length === 0 || !homelabResolved || bannerHosted)
        return undefined;
      const homelabSettings = singleDeployment
        ? `/settings?tab=homelab&kit_deployment_id=${encodeURIComponent(singleDeployment.id)}`
        : "/settings?tab=homelab";
      return {
        servers: [
          {
            id: "add-server",
            label: tr("ui.homelab.newNode"),
            href: addServerHref(),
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
            qr: page.url.origin,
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
    },
  );

  function hasManagedRuntimeLease(item: StackDashboardItem | null): boolean {
    if (!item) return false;
    return (
      item.server_provisioning_mode === "kombify-cloud" ||
      item.server_mode === "monthly-runtime" ||
      item.runtime_lane === "monthly-runtime" ||
      Boolean(item.lease_id?.trim())
    );
  }

  function managedRuntimeProviderLabel(item: StackDashboardItem): string {
    return (
      item.provider_id ||
      item.lease_provider ||
      item.simulate_provider_id ||
      item.provider ||
      tr("ui.homelabDashboardPage.managedRuntime")
    );
  }

  function managedRuntimeServerHref(item: StackDashboardItem): string {
    return item.lease_id ? serverDetailsHref(`lease:${item.lease_id}`) : "#";
  }

  function isDashboardServer(server: StackOperationServer): boolean {
    if (isManagedRuntimeServer(server)) return true;
    if (!server.approved) return false;
    if (server.assignment === "stack") return true;
    return server.assignment === "unassigned" && server.assignable !== false;
  }
  // ── Dashboard presets ────────────────────────────────────────────────
  // One data load above feeds whichever preset the owner picked in Settings.
  let peopleState = $state<SectionState<PersonEntry>>({ state: "loading" });
  let devicesState = $state<SectionState<DeviceEntry>>({ state: "loading" });
  let peopleLoadKey = "";

  // The connection of each Modern Homelab between home and cloud, decided by
  // the server (S7). Other kits carry no link and show nothing.
  let linkLines = $derived(
    deployments.flatMap((deployment) =>
      modernHeaderLines(deployment.federation_link).map((line, index) => ({
        id: `${deployment.id}:${index}`,
        deploymentId: deployment.id,
        ...line,
      })),
    ),
  );
  // The Cloud server's confirmation at home (S6a2): one start at a time, and
  // the header follows it closely while the home server waits.
  let confirmStarting = $state<string | null>(null);
  let confirmError = $state<string | null>(null);
  let memberConfirmationOpen = $derived(
    deployments.some((deployment) =>
      ["awaiting_approval", "confirming", "installed"].includes(
        deployment.federation_link?.member?.state ?? "",
      ),
    ),
  );
  async function refreshHomelabDeployments() {
    try {
      const value = await getHomelab();
      homelab = value;
      deployments = (value?.kit_deployments ?? []).map(
        normalizeStackDashboardItem,
      );
    } catch {
      // The next refresh tries again; the header keeps what it showed.
    }
  }
  async function startConfirmAtHome(deploymentId: string) {
    if (confirmStarting) return;
    confirmStarting = deploymentId;
    confirmError = null;
    try {
      await confirmCloudServerAtHome(deploymentId);
      await refreshHomelabDeployments();
    } catch {
      // Another tab or a running deploy may already be asking at home.
      await refreshHomelabDeployments();
      if (!memberConfirmationOpen)
        confirmError = tr("stack.link.confirm.failed");
    } finally {
      confirmStarting = null;
    }
  }
  $effect(() => {
    if (!memberConfirmationOpen) return;
    const timer = setInterval(() => {
      if (document.visibilityState === "hidden") return;
      void refreshHomelabDeployments();
    }, 5_000);
    return () => clearInterval(timer);
  });
  let showStrata = $derived(
    dashboardPreset.current === "strata" &&
      deployments.length > 0 &&
      Boolean(operations) &&
      hasServerInventory,
  );
  let nodeViews = $derived<NodeView[]>(
    buildNodeViews(
      dashboardServers,
      canonicalOnlyServers,
      canonicalServers,
      canonicalServices,
      primaryWorkloadKeys(deployments),
    ),
  );

  // The wizard run's notice belongs to the one Node its rollout targets: the
  // job's server, else a Node of the run's deployment. Only a homelab with no
  // Node at all shows it at the top.
  let wizardRunNotice = $derived(
    activeWizardRun && wizardRunNeedsAttention(activeWizardRun)
      ? activeWizardRun
      : null,
  );
  let wizardRunNodeKey = $derived.by(() => {
    const run = wizardRunNotice;
    if (!run || !hasServerInventory || nodeViews.length === 0) return null;
    const target = run.target_server_id || run.node_id || "";
    const node =
      (target &&
        nodeViews.find(
          (candidate) =>
            candidate.server?.id === target ||
            candidate.nodeId === target ||
            candidate.canonical?.id === target,
        )) ||
      nodeViews.find(
        (candidate) => candidate.deploymentId === run.kit_deployment_id,
      ) ||
      nodeViews[0];
    return node?.key ?? null;
  });

  // Top placement is only for a homelab whose Node list is settled and empty:
  // while inventory loads the notice waits instead of flashing above Nodes.
  let wizardRunTopNotice = $derived(
    Boolean(wizardRunNotice) &&
      !wizardRunNodeKey &&
      homelabResolved &&
      (deployments.length === 0 ||
        (operationsResolved &&
          (canonicalInventoryResolved || canonicalInventoryUnavailable) &&
          !hasServerInventory)),
  );

  // What one Node card has to say, as one line each. The card shows the most
  // severe line in its fixed status line; the details open only on click.
  function nodeMessages(node: NodeView): NodeMessage[] {
    const messages: NodeMessage[] = [];
    const run = wizardRunNotice;
    if (run && node.key === wizardRunNodeKey) {
      const failed = run.status === "failed";
      messages.push({
        id: "wizard-run",
        kind: "wizard-run",
        tone: failed ? "warning" : "info",
        summary:
          (!failed && jobStepLabel(run.job?.step)) ||
          tr(wizardRunTitleKey(run)),
      });
    }
    const server = node.server;
    if (server) {
      if (!restoreCoversRollout && isSameServer(runtimeJobServer, server)) {
        messages.push({
          id: "rollout",
          kind: "rollout",
          tone: "info",
          summary: rolloutStep ?? tr("ui.homelab.runtimeRollout"),
        });
      }
      if (!restoreCoversRollout && nodeShowsFailure(server)) {
        messages.push({
          id: "latest-failure",
          kind: "latest-failure",
          tone: "error",
          summary: latestFailureSummary,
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

  // The Node list renders as cards; its own notices go to its status line
  // instead of boxes above it, so the list never has to make way for them.
  let completeListShown = $derived(
    deployments.length > 0 &&
      Boolean(operations) &&
      hasServerInventory &&
      !showStrata,
  );

  // Messages about the Node list itself, shown in the status line below it.
  let listMessages = $derived.by<NodeMessage[]>(() => {
    const messages: NodeMessage[] = [];
    if (completeListShown) {
      if (quickActions.error) {
        messages.push({
          id: "app-action-failed",
          kind: "app-action-failed",
          tone: "error",
          summary: quickActions.error,
        });
      }
      if (operationsError) {
        messages.push({
          id: "evidence-stale",
          kind: "evidence-stale",
          tone: "warning",
          summary: tr("ui.homelab.evidenceStale"),
        });
      } else if (operationsFromCache) {
        messages.push({
          id: "reconfirming",
          kind: "reconfirming",
          tone: "info",
          summary: tr("ui.homelab.reconfirming"),
        });
      }
      if (!sessionRenewalRequired && !error && dataStale) {
        messages.push({
          id: "stale",
          kind: "stale",
          tone: "warning",
          summary: tr("ui.homelabDashboardPage.lastVerifiedStateRetainedThe"),
        });
      }
      if (operationsUnavailableOutcome) {
        messages.push({
          id: "operations-unavailable",
          kind: "operations-unavailable",
          tone: "error",
          summary:
            resolveGuidance(operationsUnavailableOutcome).title ||
            tr("ui.homelab.evidenceStale"),
        });
      }
      if (reviewStartDeployment) {
        messages.push({
          id: "rollout-ready",
          kind: "rollout-ready",
          tone: "info",
          summary: tr("ui.homelab.nodeConnected"),
          startOpen: page.url.searchParams.get("phase") === "review",
        });
      }
    }
    if (reconnectOutcome) {
      messages.push({
        id: "reconnect-outcome",
        kind: "reconnect-outcome",
        tone:
          reconnectOutcome.tone === "error"
            ? "error"
            : reconnectOutcome.tone === "warning"
              ? "warning"
              : "info",
        summary: reconnectOutcome.title,
      });
    }
    if (decommissionError) {
      messages.push({
        id: "decommission-error",
        kind: "decommission-error",
        tone: "error",
        summary: decommissionError,
      });
    }
    return messages;
  });

  async function refreshWizardRun() {
    try {
      activeWizardRun = await getActiveWizardRun();
    } catch {
      // The next dashboard refresh retries; an unreadable run shows nothing.
    }
  }

  function deploymentName(deploymentId: string): string {
    return (
      deployments.find((deployment) => deployment.id === deploymentId)?.name ||
      tr("ui.homelabDashboardPage.stackkitDeployment")
    );
  }

  function nodeHref(node: NodeView): string {
    return node.server
      ? serverDetailsHref(node.server.id, node.server.kit_deployment_id)
      : serverDetailsHref(node.nodeId, node.deploymentId || undefined);
  }

  function nodeNameFor(server: DashboardServer | null): string | null {
    if (!server) return null;
    return (
      nodeViews.find(
        (node) =>
          node.server?.id === server.id &&
          node.server.kit_deployment_id === server.kit_deployment_id,
      )?.name ?? null
    );
  }

  const unhealthyConnections = new Set(["offline", "stale", "degraded", "revoked"]);
  let strataFacts = $derived<StatusFacts>({
    nodes: nodeViews.length,
    unhealthyNodes: nodeViews.filter(
      (node) =>
        node.axes.health === "degraded" ||
        node.axes.health === "unhealthy" ||
        unhealthyConnections.has(node.axes.connection),
    ).length,
    alerts: operations?.kpis.active_alerts ?? 0,
    rolloutNode: nodeNameFor(runtimeJobServer),
    failureNode: nodeNameFor(failureServer),
  });
  let strataRollout = $derived(
    runtimeJobServer && !restoreCoversRollout
      ? {
          nodeKey: `${runtimeJobServer.kit_deployment_id}:${runtimeJobServer.id}`,
          label:
            rolloutStep ??
            tr("dashboard.rollout.label", {
              phase: statusLabel(
                operations?.runtimeLifecycle?.current_phase ||
                  operations?.currentJob?.step ||
                  "pending",
              ),
            }),
          progress: Math.max(
            0,
            Math.min(100, operations?.currentJob?.progress ?? 0),
          ),
        }
      : null,
  );

  let peopleTimer: ReturnType<typeof setTimeout> | undefined;
  let peopleRereads = 0;
  let peopleRead = 0;
  onDestroy(() => {
    peopleRead += 1;
    clearTimeout(peopleTimer);
  });

  /** People come from the home server; its newer answer is collected behind. */
  async function loadDashboardPeople(ids: string[], ownerName: string) {
    clearTimeout(peopleTimer);
    const read = ++peopleRead;
    const people = await loadPeople(
      ids,
      ownerName,
      homelab?.homelab?.identity_authority,
    );
    if (read !== peopleRead) return;
    peopleState = people;
    if (
      people.state === "ready" &&
      people.refreshNeeded &&
      peopleRereads < PEOPLE_REREADS
    ) {
      peopleRereads += 1;
      peopleTimer = setTimeout(
        () => void loadDashboardPeople(ids, ownerName),
        PEOPLE_REREAD_MS,
      );
    }
  }

  /**
   * People and devices load beside the fleet, never in front of it: each
   * source settles into its own honest state.
   */
  async function loadPeopleAndDevices() {
    const ids = deployments.map((deployment) => deployment.id);
    const key = ids.slice().sort().join("\u0000");
    const ownerName =
      authStore.cloudUser?.name || authStore.cloudUser?.email || tr("ui.homelabDashboardPage.you");
    if (key !== peopleLoadKey) {
      peopleLoadKey = key;
      peopleState = { state: "loading" };
      devicesState = { state: "loading" };
    }
    peopleRereads = 0;
    void loadDashboardPeople(ids, ownerName);
    const devices = await loadDevices(ownerName);
    if (key === peopleLoadKey) devicesState = devices;
  }

  // Service detail sheet, deep-linked as `?service=<id>` like the Services
  // page: a click pushes the address, back closes it.
  let detailServiceId = $state<string | null>(null);
  let detailService = $derived(
    detailServiceId
      ? (canonicalServices.find((service) => service.id === detailServiceId) ??
          null)
      : null,
  );
  let detailNodeName = $derived(
    detailService
      ? nodeViews.find(
          (node) =>
            node.apps.includes(detailService!) ||
            node.system.includes(detailService!),
        )?.name
      : undefined,
  );

  /** Every component of the opened application on the same server. */
  let detailMembers = $derived.by(() => {
    const lead = detailService;
    if (!lead) return [];
    const key = lead.application_key?.trim().toLowerCase();
    if (!key) return [lead];
    const group = canonicalServices.filter(
      (service) =>
        service.server_id === lead.server_id &&
        service.application_key?.trim().toLowerCase() === key,
    );
    return group.includes(lead) ? group : [lead, ...group];
  });
  let detailTab = $state<ServiceDetailTab>("overview");

  function openServiceSheet(serviceId: string) {
    detailTab = "overview";
    detailServiceId = serviceId;
    const url = new URL(page.url.href);
    url.searchParams.set("service", serviceId);
    pushState(url, {});
  }

  function closeServiceSheet() {
    if (!detailServiceId) return;
    detailServiceId = null;
    const url = new URL(page.url.href);
    url.searchParams.delete("service");
    pushState(url, {});
  }

  function syncServiceSheetFromLocation() {
    detailServiceId = new URL(window.location.href).searchParams.get("service");
  }
</script>

<!-- Desktop keeps the header and KPI strip in view; each inventory list
     owns its overflow. Narrow screens keep one normal page scroll. -->
<div
  class="mx-auto max-w-[90rem] p-4 md:p-6 {hasServerInventory && operations
    ? `flex flex-col lg:h-full lg:min-h-0 lg:py-4 ${showStrata ? 'lg:overflow-y-auto' : 'lg:overflow-hidden'}`
    : ''}"
  data-testid="stacks-dashboard"
>
  <!-- Declared once at the root so both server surfaces report the same
       Reconnect result instead of one of them staying silent. -->
  {#snippet reconnectOutcomeBanner()}
    {#if reconnectOutcome}
      <div
        class="mt-4"
        data-testid="reconnect-outcome"
        data-tone={reconnectOutcome.tone}
      >
        <ErrorCallout
          tone={reconnectOutcome.tone}
          title={reconnectOutcome.title}
          message={reconnectOutcome.body}
        />
      </div>
    {/if}
  {/snippet}

  {#snippet runtimeProgressCard()}
    <section
      data-kx="plate"
      class="p-5"
      data-testid="runtime-lifecycle-progress"
      aria-label={tr("ui.homelab.rolloutProgress")}
    >
      <div class="flex items-start justify-between gap-4">
        <div>
          <p class="text-sm font-medium text-foreground">{tr("ui.homelab.runtimeRollout")}</p>
          <p class="mt-1 text-sm text-muted-foreground">
            {rolloutStep ??
              tr("ui.homelabDashboardPage.thePersistedRolloutIsWaiting")}
          </p>
        </div>
        <span
          data-kx="status"
          data-status={statusKind(operations?.currentJob?.state || "pending")}
          class="inline-flex items-center rounded-full px-2.5 py-0.5 text-xs font-medium"
        >
          {statusLabel(operations?.currentJob?.state || "pending")}
        </span>
      </div>
      <div class="mt-4 h-2 overflow-hidden rounded-full bg-muted">
        <div
          class="h-full rounded-full bg-primary transition-[width]"
          style={`width: ${Math.max(0, Math.min(100, operations?.currentJob?.progress ?? 0))}%`}
        ></div>
      </div>
      <div
        class="mt-2 flex flex-wrap justify-between gap-2 text-xs text-muted-foreground"
      >
        <span>
          {tr("ui.homelab.phase", {
            phase: statusLabel(
              operations?.runtimeLifecycle?.current_phase ||
              operations?.currentJob?.step ||
              "pending",
            ),
          })}
        </span>
        <span>{formatPercent(operations?.currentJob?.progress ?? 0)}</span>
      </div>
    </section>
  {/snippet}

  <!-- The latest failed operation with its guidance and, for a failed
       cleanup, the exact cleanup action. -->
  {#snippet latestFailureNotice(surface: string, testId: string)}
    {#if latestFailureOutcome}
      <FailureNotice
        summary={latestFailureSummary}
        failureId={operations?.latestFailure?.job_id || latestFailureSummary}
        {testId}
      >
        {#snippet details()}
          {@render latestFailureGuidance(surface)}
        {/snippet}
      </FailureNotice>
    {/if}
  {/snippet}

  {#snippet latestFailureGuidance(surface: string)}
    {#if latestFailureOutcome}
      {#if failedCleanupAction && !deletionRetriesByItself && ["destroy", "decommission"].includes(operations?.latestFailure?.type?.toLowerCase() ?? "")}
        <Button
          variant="destructive"
          size="sm"
          class="mb-2"
          testId="retry-destroy-cleanup"
          onclick={retryDestroyCleanup}
          disabled={cleaningCustodyLeaseId !== null}
        >
          {failedCleanupAction.action === "resolve_custody"
            ? tr("ui.homelabDashboardPage.resolveExactRecord")
            : tr("ui.homelabDashboardPage.retryExactCleanup")}
        </Button>
      {/if}
      <GuidancePanel
        outcome={latestFailureOutcome}
        {surface}
        resourceId={operations?.latestFailure?.kit_deployment_id ||
          homelab?.homelab?.id}
        resourceName={operations?.latestFailure?.kit_deployment_name ||
          homelabTitle}
        onRetry={retryOperations}
        retrying={retryingOperations}
        compact
      />
      {#if operations?.latestFailure?.error || operations?.latestFailure?.message}
        <details class="mt-2 text-xs text-muted-foreground">
          <summary class="cursor-pointer select-none">
            {tr("errorCallout.details")}
          </summary>
          <p class="mt-1 font-mono break-words">
            {operations.latestFailure.error || operations.latestFailure.message}
          </p>
        </details>
      {/if}
    {/if}
  {/snippet}

  {#snippet wizardRunNodeNotice(node: NodeView)}
    {#if wizardRunNotice && node.key === wizardRunNodeKey}
      <WizardRunBanner run={wizardRunNotice} onChanged={refreshWizardRun} />
    {/if}
  {/snippet}

  <!-- The full details of one Node message; they render inside the overlay
       the card's status line opens. -->
  {#snippet nodeMessageDetail(node: NodeView, message: NodeMessage)}
    {#if message.kind === "wizard-run"}
      {@render wizardRunNodeNotice(node)}
    {:else if message.kind === "rollout"}
      {@render runtimeProgressCard()}
    {:else if message.kind === "latest-failure"}
      {@render latestFailureGuidance("stacks.hub.server")}
    {:else if message.kind === "precheck"}
      <p class="text-sm text-foreground/90">{tr("ui.node.precheckFailed")}</p>
    {:else if message.kind === "own-home" && node.canonical}
      <ServerHomeCard server={node.canonical} onChanged={() => load()} plain />
    {:else if message.kind === "telemetry"}
      <p class="text-sm text-foreground/90">{tr("ui.node.noTelemetry")}</p>
    {:else if message.kind === "outcome"}
      {@const outcome = actionableServerOutcome(node.server, node.canonical)}
      {#if outcome}
        <GuidancePanel
          {outcome}
          surface="stacks.hub.server"
          resourceId={node.canonical?.id || node.server?.id}
          resourceName={node.name}
          onRetry={node.server?.lease_id &&
          canReconnectManagedRuntime(node.server)
            ? () => node.server?.lease_id && reconnectManagedRuntime(node.server.lease_id)
            : undefined}
          retrying={Boolean(
            node.server?.lease_id &&
              reconnectingLeaseId === node.server.lease_id,
          )}
          compact
        />
      {/if}
    {/if}
  {/snippet}

  {#snippet listMessageDetail(message: NodeMessage)}
    {#if message.kind === "app-action-failed"}
      <p class="text-sm text-foreground/90" data-testid="app-action-failed">
        {message.summary}
      </p>
    {:else if message.kind === "evidence-stale"}
      <div data-testid="operations-evidence-stale" class="space-y-1">
        <p class="text-sm text-foreground/90">
          {tr("ui.homelab.evidenceStaleBody")}
        </p>
        {#if operationsError}
          <details class="text-xs text-muted-foreground">
            <summary class="cursor-pointer select-none">
              {tr("errorCallout.details")}
            </summary>
            <p class="mt-1 font-mono break-words">{operationsError}</p>
          </details>
        {/if}
        {@render retryButton()}
      </div>
    {:else if message.kind === "reconfirming"}
      <p class="text-sm text-foreground/90" data-testid="operations-evidence-reconfirming">
        {tr("ui.homelab.reconfirming")}
      </p>
    {:else if message.kind === "stale"}
      <div class="space-y-2" data-testid="stacks-stale-notice">
        <p class="text-sm text-foreground/90">
          {tr("ui.homelabDashboardPage.lastVerifiedStateRetainedThe")}
        </p>
        {@render retryButton()}
      </div>
    {:else if message.kind === "operations-unavailable" && operationsUnavailableOutcome}
      <GuidancePanel
        outcome={operationsUnavailableOutcome}
        surface="stacks.hub"
        resourceId={homelab?.homelab?.id}
        resourceName={homelabTitle}
        onRetry={retryOperations}
        retrying={retryingOperations}
      />
    {:else if message.kind === "rollout-ready"}
      <div class="space-y-2" data-testid="stackkit-rollout-guidance">
        <p class="text-sm text-foreground/90">
          {tr("ui.homelab.reviewHint")}
        </p>
        {@render reviewStartButton()}
      </div>
    {:else if message.kind === "reconnect-outcome" && reconnectOutcome}
      <p class="text-sm text-foreground/90" data-testid="reconnect-outcome">
        {reconnectOutcome.body}
      </p>
    {:else if message.kind === "decommission-error"}
      <ErrorCallout message={decommissionError} />
    {/if}
  {/snippet}

  {#snippet headerActions()}
    <!-- The overview offers one action of its own: another server. Use-case
         changes live on Apps and on each server, transfer in the homelab
         settings, review + start in the rollout notice, and a retry only
         where loading failed or the data is stale. -->
    {#if deployments.length > 0 && homelabResolved && !bannerHosted && !restoreLeads}
      <div
        class="flex flex-wrap items-center gap-2"
        data-testid="stack-action-bar"
      >
        <Button
          variant="primary"
          testId="add-server-button"
          anchor="homelab-add-server"
          onclick={() => goto(addServerHref())}
        >
          <Plus class="h-4 w-4" />
          {tr("ui.homelab.newNode")}
        </Button>
      </div>
    {/if}
  {/snippet}

  {#snippet reviewStartButton()}
    <Button
      variant="primary"
      size="sm"
      testId="review-start-button"
      onclick={() => startRollout(reviewStartDeployment?.id)}
      disabled={!reviewStartDeployment || rolloutLoading}
    >
      <Play class="h-4 w-4" />
      {rolloutLoading ? tr("ui.homelabDashboardPage.starting") : tr("ui.homelabDashboardPage.reviewStart")}
    </Button>
  {/snippet}

  {#snippet retryButton()}
    <Button
      variant="secondary"
      size="sm"
      testId="dashboard-refresh-button"
      onclick={() => void load()}
      disabled={loading}
    >
      <RefreshCw class="h-4 w-4 {loading ? 'animate-spin' : ''}" />
      {loading ? tr("errorCallout.retrying") : tr("errorCallout.retry")}
    </Button>
  {/snippet}

  {#snippet nodeControls(node: NodeView)}
    <NodeActions
      {node}
      {operationsEvidenceFresh}
      assigning={Boolean(node.server && assigningWorkerId === node.server.id)}
      reconnecting={Boolean(
        node.server?.lease_id && reconnectingLeaseId === node.server.lease_id,
      )}
      {canRollout}
      {rolloutLoading}
      retryLabel={node.server &&
      failureRetryLabel &&
      isSameServer(failureServer, node.server)
        ? failureRetryLabel
        : undefined}
      broughtAlongRetry={Boolean(
        node.server &&
          !isManagedRuntimeServer(node.server) &&
          failureRetryLabel &&
          isSameServer(failureServer, node.server) &&
          deployments.some(
            (deployment) =>
              deployment.id === node.server?.kit_deployment_id &&
              isModernDeployment(deployment),
          ),
      )}
      retrying={retryingOperations}
      canReconnect={node.server ? canReconnectManagedRuntime(node.server) : false}
      onAssign={() =>
        node.server &&
        assignWorkerToDeployment(node.server.kit_deployment_id, node.server.id)}
      onDeploy={() => node.server && startRollout(node.server.kit_deployment_id)}
      onRetry={retryOperations}
      onReconnect={() =>
        node.server?.lease_id && reconnectManagedRuntime(node.server.lease_id)}
      onOpenDetails={() => goto(nodeHref(node))}
    />
  {/snippet}

  {#if !showStrata && !bannerHosted}
    <div
      class={hasServerInventory ? "mb-3 shrink-0" : "mb-6"}
      data-testid="homelab-header"
    >
      <!-- The Stack Identity header as on Cloud's home: the greeting over the
           homelab's name, with its character or its v2 lockup at Cloud's
           size. No second badge beside the actions. -->
      <header
        class="flex flex-wrap items-center justify-between gap-x-4 gap-y-3 py-5"
      >
        <div class="min-w-0">
          <p
            class="truncate text-sm text-muted-foreground"
            data-testid="homelab-greeting"
          >
            {dashboardGreeting()}
          </p>
          <HomelabTitle
            identity={$stackIdentity}
            fallback={homelabTitle}
            class="text-2xl leading-tight font-semibold text-foreground sm:text-[30px]"
          />
        </div>
        {@render headerActions()}
      </header>
    </div>
  {/if}

  {#if linkLines.length > 0}
    <div class="mb-3 shrink-0" data-testid="homelab-link-status">
      {#each linkLines as line (line.id)}
        {#if line.action}
          <StatusState
            size="inline"
            kind={line.kind}
            title={line.title}
            description={line.description}
          >
            {#snippet actions()}
              <Button
                variant="secondary"
                size="sm"
                testId="homelab-confirm-at-home"
                disabled={confirmStarting !== null}
                onclick={() => startConfirmAtHome(line.deploymentId)}
              >
                {line.action}
              </Button>
            {/snippet}
          </StatusState>
        {:else}
          <StatusState
            size="inline"
            kind={line.kind}
            title={line.title}
            description={line.description}
          />
        {/if}
      {/each}
      {#if confirmError}
        <StatusState size="inline" kind="error" title={confirmError} />
      {/if}
    </div>
  {/if}

  <!-- Under the title only what no server card can hold: a rollout or a
       failure without a server. The overview figures come next
       (stack-kpi-strip), then the server rows. -->
  {#if restorableDeployments.length > 0}
    <!-- Takes no room while the server of every managed home answers. -->
    <div class="shrink-0 space-y-3 has-[section]:mb-4">
      {#each restorableDeployments as deployment (deployment.id)}
        <HomeRestore
          stackId={deployment.id}
          name={deployments.length > 1 ? deploymentName(deployment.id) : ""}
          serverGone={canonicalInventoryAuthoritative &&
            !canonicalServers.some(
              (server) => server.kit_deployment_id === deployment.id,
            )}
          asked={deployment.id === askedRestoreId}
          failedAt={rolloutFailedAt(deployment.id)}
          onState={(state) => (restoreStates[deployment.id] = state)}
          onChanged={refreshDashboardContext}
        >
          {#snippet failureHelp()}
            {@render latestFailureGuidance("stacks.hub")}
          {/snippet}
        </HomeRestore>
      {/each}
    </div>
  {/if}

  {#if deployments.length > 0 && operations && !restoreCoversRollout && ((showRuntimeProgress && !runtimeJobServer) || (showLatestFailurePanel && latestFailureOutcome && !failureServer))}
    <div
      class="{hasServerInventory ? 'mb-3' : 'mb-6'} space-y-3"
      data-testid="homelab-health"
    >
      {#if showRuntimeProgress && !runtimeJobServer}
        {@render runtimeProgressCard()}
      {/if}
      {#if showLatestFailurePanel && latestFailureOutcome && !failureServer}
        {@render latestFailureNotice("stacks.hub", "latest-failure-notice")}
      {/if}
    </div>
  {/if}

  {#if wizardRunNotice && wizardRunTopNotice}
    <div class="mb-6">
      <WizardRunBanner run={wizardRunNotice} onChanged={refreshWizardRun} />
    </div>
  {/if}

  {#if sessionRenewalRequired}
    <div class="mb-6">
      <SessionRenewalPanel
        bodyKey={sessionRenewalBodyKey}
        onRenewed={() => load()}
      />
    </div>
  {:else if error}
    <div class="mb-6" data-testid="stacks-error-panel">
      <ErrorCallout
        title={tr("dashboard.error.title")}
        message={tr("dashboard.error.body")}
        details={error}
        onRetry={() => void load()}
        retrying={loading}
        retryInSeconds={loadRetrySeconds}
      />
    </div>
  {:else if dataStale && !completeListShown}
    <div class="mb-6" data-testid="stacks-stale-notice">
      <ErrorCallout
        tone="warning"
        message={tr("ui.homelabDashboardPage.lastVerifiedStateRetainedThe")}
        onRetry={() => void load()}
        retrying={loading}
        retryInSeconds={loadRetrySeconds}
      />
    </div>
  {/if}

  {#if deployments.length > 0 && operationsUnavailableOutcome && !completeListShown}
    <div class="mb-6">
      <GuidancePanel
        outcome={operationsUnavailableOutcome}
        surface="stacks.hub"
        onRetry={retryOperations}
        retrying={retryingOperations}
      />
    </div>
  {/if}

  <!-- Two skeletons, not one, because the two sections arrive separately.
       The homelab one clears as soon as the homelab lands; only the operations
       area keeps waiting for the per-deployment reads behind it. -->
  {#if loading && !homelabResolved}
    <section
      class="mb-8 space-y-4"
      data-testid="dashboard-loading-state"
      aria-label={tr("ui.homelab.loading")}
      aria-busy="true"
    >
      <LoadingNote label={tr("ui.homelab.loading")} />
    </section>
  {/if}

  {#if loading && homelabResolved && deployments.length > 0 && !operations && !operationsError}
    <section
      class="mb-8 space-y-4"
      data-testid="dashboard-operations-loading-state"
      aria-label={tr("ui.homelab.loadingOperations")}
      aria-busy="true"
    >
      <LoadingNote label={tr("ui.homelab.loadingOperations")} />
    </section>
  {/if}

  {#if deployments.length > 0 && operations}
    <section
      class={hasServerInventory
        ? "flex flex-1 flex-col gap-3 lg:min-h-0"
        : "mb-8 space-y-6"}
      data-testid="stack-operations-dashboard"
      aria-label={tr("ui.homelab.operations")}
    >
      {#if operationsFromCache && !operationsError && !completeListShown}
        <!-- The cached snapshot is on screen so the dashboard is readable at
             once. Say plainly that it is not yet reconfirmed, because the
             mutation controls are disabled for exactly that reason. -->
        <p
          class="text-sm text-muted-foreground"
          data-testid="operations-evidence-reconfirming"
          role="status"
        >
          {tr("ui.homelab.reconfirming")}
        </p>
      {/if}

      {#if operationsError && !completeListShown}
        <ErrorCallout
          tone="warning"
          testId="operations-evidence-stale"
          title={tr("ui.homelab.evidenceStale")}
          message={tr("ui.homelab.evidenceStaleBody")}
          details={operationsError}
          onRetry={() => void load()}
          retrying={loading}
        />
      {/if}

      {#if reviewStartDeployment && !completeListShown}
        <section
          class="rounded-lg border border-primary/40 bg-primary/10 p-4"
          data-testid="stackkit-rollout-guidance"
          role="status"
        >
          <p class="font-medium text-foreground">
            {tr("ui.homelab.nodeConnected")}
          </p>
          <p class="mt-1 text-sm text-muted-foreground">
            {tr("ui.homelab.reviewHint")}
          </p>
          <div class="mt-3">{@render reviewStartButton()}</div>
        </section>
      {/if}

      <!-- Review/waiting guidance can sit under the title. A failed job must
           not: that belongs in history and on the Node or service card. -->
      {#if !showStrata && showHomepageReadinessLine && !restoreCoversRollout && (homepageReadinessText || !hasServerInventory)}
        <div
          class="flex min-w-0 flex-wrap items-center gap-2 text-sm"
          data-testid="stack-readiness-line"
        >
          {#if homepageReadinessText}
            <span class="text-muted-foreground">{homepageReadinessText}</span>
          {:else}
            <span class="text-muted-foreground">
              {tr("ui.homelab.noInventory")}
            </span>
          {/if}
        </div>
      {/if}

      {#if hasServerInventory}
        {#if showStrata}
          <StrataDashboard
            title={homelabTitle}
            identity={$stackIdentity}
            nodes={nodeViews}
            facts={strataFacts}
            stats={{
              apps: dashboardServiceCount,
              appsNote: showRuntimeProgress
                ? tr("dashboard.apps.rollingOut")
                : dashboardRunningServiceCount > 0 ||
                    canonicalServices.some(
                      (service) => serviceState(service).label,
                    )
                  ? tr("dashboard.apps.running", {
                      count: dashboardRunningServiceCount,
                    })
                  : tr("dashboard.apps.noHealth"),
              alerts: operations.kpis.active_alerts,
              connected: dashboardConnectedServerCount,
            }}
            rollout={strataRollout}
            quickActions={strataQuickActions}
            {deploymentName}
            {nodeHref}
            onOpenService={openServiceSheet}
            people={peopleState}
            devices={devicesState}
            nodeMessages={(node) =>
              nodeMessages(node).filter(
                (message) =>
                  message.kind === "wizard-run" ||
                  // A stopped change of a Modern Homelab blocks every other
                  // change until it is restarted here.
                  (message.kind === "latest-failure" &&
                    Boolean(failureRetryLabel) &&
                    deployments.some(
                      (deployment) =>
                        deployment.id === node.server?.kit_deployment_id &&
                        isModernDeployment(deployment),
                    )),
              )}
          >
            {#snippet actions()}
              {@render headerActions()}
            {/snippet}
            {#snippet nodeMessageDetails(node, message)}
              {@render nodeMessageDetail(node, message)}
            {/snippet}
          </StrataDashboard>
        {:else}
          <!-- The overview figures read before the server rows; each one
               links on to its page. -->
          <div
            data-kx="plate"
            class="grid shrink-0 grid-cols-2 overflow-hidden text-sm sm:flex sm:divide-x sm:divide-border"
            data-testid="stack-kpi-strip"
          >
            <a
              class="flex min-w-0 flex-1 items-center gap-1.5 px-3 py-2 transition-colors hover:bg-muted/30"
              href={tileHref("servers")}
            >
              <Server class="h-4 w-4 shrink-0 text-primary" />
              <span class="truncate text-xs text-muted-foreground">{tr("ui.dashboard.nodes")}</span>
              <span class="font-semibold text-foreground">
                {dashboardServerCount}
              </span>
              <span
                class="truncate text-xs text-muted-foreground"
                data-testid="worker-connected-count"
                >{tr("ui.homelab.connectedOfTotal", { connected: dashboardConnectedServerCount, total: dashboardServerCount })}</span
              >
            </a>
            <a
              class="flex min-w-0 flex-1 items-center gap-1.5 px-3 py-2 transition-colors hover:bg-muted/30"
              href={tileHref("health")}
              title={tr("ui.homelab.heartbeat")}
            >
              <HeartPulse class="h-4 w-4 shrink-0 text-success" />
              <span class="truncate text-xs text-muted-foreground">{tr("ui.dashboard.healthy")}</span>
              <span class="font-semibold text-foreground">
                {dashboardHealthyServerCount}
              </span>
            </a>
            <a
              class="flex min-w-0 flex-1 items-center gap-1.5 px-3 py-2 transition-colors hover:bg-muted/30"
              href={tileHref("services")}
              data-testid="stack-running-services-kpi"
            >
              <Waypoints class="h-4 w-4 shrink-0 text-info" />
              <span class="truncate text-xs text-muted-foreground">{tr("ui.dashboard.services")}</span>
              <span
                class="font-semibold text-foreground"
                data-testid="metric-card-value"
              >
                {dashboardRunningServiceCount}
              </span>
              <span class="truncate text-xs text-muted-foreground">
                {tr("ui.homelab.recorded", { count: dashboardServiceCount })}
              </span>
            </a>
            {#if devicesState.state === "ready"}
              <a
                class="flex min-w-0 flex-1 items-center gap-1.5 px-3 py-2 transition-colors hover:bg-muted/30"
                href="#dashboard-people-title"
                data-testid="stack-devices-kpi"
              >
                <MonitorSmartphone class="h-4 w-4 shrink-0 text-primary" />
                <span class="truncate text-xs text-muted-foreground">{tr("ui.dashboard.devices")}</span>
                <span class="font-semibold text-foreground">
                  {devicesState.items.length}
                </span>
                <span class="truncate text-xs text-muted-foreground">
                  {tr("ui.homelab.onlineCount", { count: devicesState.items.filter((item) => item.online).length })}
                </span>
              </a>
            {/if}
            <a
              class="flex min-w-0 flex-1 items-center gap-1.5 px-3 py-2 transition-colors hover:bg-muted/30"
              href={tileHref("alerts")}
              title={statusLabel(operations.monitoring.status)}
            >
              <AlertTriangle class="h-4 w-4 shrink-0 text-warning" />
              <span class="truncate text-xs text-muted-foreground">{tr("ui.dashboard.alerts")}</span>
              <span class="font-semibold text-foreground">
                {operations.kpis.active_alerts}
              </span>
            </a>
          </div>
          <CompleteDashboard
            nodes={nodeViews}
            {deploymentName}
            {nodeHref}
            onOpenService={openServiceSheet}
            people={peopleState}
            devices={devicesState}
            {canonicalInventoryUnavailable}
            {nodeMessages}
            {listMessages}
          >
            {#snippet nodeMessageDetails(node, message)}
              {@render nodeMessageDetail(node, message)}
            {/snippet}
            {#snippet nodeActions(node)}
              {@render nodeControls(node)}
            {/snippet}
            {#snippet listMessageDetails(message)}
              {@render listMessageDetail(message)}
            {/snippet}
          </CompleteDashboard>
        {/if}
        {#if showStrata}
          {@render reconnectOutcomeBanner()}
          {#if decommissionError}
            <ErrorCallout class="mt-4" message={decommissionError} />
          {/if}
        {/if}
      {/if}

      {#if custodyLeases.length > 0 && !restoreCoversRollout}
        <CustodyLeasesPanel
          {custodyLeases}
          {cleaningCustodyLeaseId}
          {resolvingCustodyLeaseId}
          {decommissionError}
          decommissionCustodyLease={(leaseId) =>
            decommissionCustodyLease(leaseId)}
          {resolveCustodyLease}
        />
      {/if}

      {#if hasServerInventory && dashboardServiceCount === 0}
        <!-- The counts live in the stats above; only an empty inventory says
             which source came back empty (owner direction 2026-09-26). -->
        <p
          class="shrink-0 pt-2 text-sm text-muted-foreground"
          data-testid="services-empty-reason"
        >
          {servicesEmptyReason}
        </p>
      {/if}
    </section>
  {:else if deployments.length > 0 && operationsError}
    <div class="mb-6 space-y-4">
      {#if operationsUnavailableOutcome}
        <GuidancePanel
          outcome={operationsUnavailableOutcome}
          surface="stacks.hub"
          resourceId={homelab?.homelab?.id}
          resourceName={homelabTitle}
          onRetry={retryOperations}
          retrying={retryingOperations}
        />
      {/if}

      {#if singleDeployment && hasManagedRuntimeLease(singleDeployment)}
        <section
          data-kx="plate"
          class="p-5"
          data-testid="partial-rollout-dashboard"
          aria-label={tr("ui.homelab.partialRollout")}
        >
          <div class="mb-4 flex items-start justify-between gap-3">
            <div>
              <p class="text-lg font-semibold text-foreground">
                {singleDeployment.name}
              </p>
              <p class="mt-1 text-sm text-muted-foreground">
                {tr("ui.homelabDashboardPage.managedRuntimeLeaseAllocationMetadata")}
              </p>
              <p
                class="mt-2 text-xs text-warning"
                data-testid="worker-connected-count"
              >
                {tr("ui.homelabDashboardPage.0VerifiedConnectedOperationsEvidence")}
              </p>
            </div>
            <span
              data-kx="status"
              data-status="warn"
              class="inline-flex items-center rounded-full px-2.5 py-0.5 text-xs font-medium"
              >{tr("ui.homelab.partialRolloutBadge")}</span
            >
          </div>

          <ServerCard
            data-testid="server-card"
            hostname={tr("ui.homelabDashboardPage.managedRuntime")}
            meta={[
              managedRuntimeProviderLabel(singleDeployment),
              tr("ui.homelabDashboardPage.managedRuntime"),
              singleDeployment.lease_id
                ? tr("dashboard.referenceId", { id: singleDeployment.lease_id })
                : "",
            ]
              .filter(Boolean)
              .join(" · ")}
            status="pending"
            statusLabel={statusLabel(singleDeployment.state || "pending")}
            address={singleDeployment.server_ip}
            detailsHref={singleDeployment.lease_id
              ? managedRuntimeServerHref(singleDeployment)
              : undefined}
          >
            {#snippet actions()}
              <div
                class="flex w-full flex-wrap items-center gap-2"
                data-testid="managed-runtime-action-row"
              >
                <Button
                  variant="primary"
                  size="sm"
                  testId="deploy-stackkit-button"
                  onclick={() => startRollout()}
                  disabled={!canRollout || rolloutLoading}
                >
                  <Play class="h-4 w-4" />
                  {rolloutLoading ? tr("ui.homelabDashboardPage.starting") : tr("ui.homelabDashboardPage.deployStackkit")}
                </Button>
                {#if singleDeployment.lease_id}
                  <Button
                    variant="secondary"
                    size="sm"
                    testId="open-server-details-link"
                    onclick={() =>
                      goto(managedRuntimeServerHref(singleDeployment))}
                  >
                    {tr("ui.node.openDetails")}
                  </Button>
                  <Button
                    variant="secondary"
                    size="sm"
                    testId="reconnect-server-button"
                    onclick={() =>
                      reconnectManagedRuntime(singleDeployment.lease_id)}
                    disabled={reconnectingLeaseId === singleDeployment.lease_id}
                  >
                    <RefreshCw class="h-4 w-4" />
                    {reconnectingLeaseId === singleDeployment.lease_id
                      ? tr("ui.homelabDashboardPage.reconnecting")
                      : tr("ui.homelabDashboardPage.reconnect")}
                  </Button>
                {/if}
              </div>
            {/snippet}
          </ServerCard>
          {@render reconnectOutcomeBanner()}
          {#if decommissionError}
            <ErrorCallout class="mt-4" message={decommissionError} />
          {/if}
        </section>
      {/if}
    </div>
  {/if}

  {#if !loading && homelabResolved && deployments.length === 0}
    <!-- The first screen of an empty homelab: the two real ways to start,
         each opening the creation wizard in its mode. -->
    <div class="max-w-3xl" data-testid="homelab-start">
      <SettingsSection
        id="homelab-start"
        title={tr("ui.homelab.start")}
        lead={tr("ui.homelab.startLead")}
      >
        <SettingsRow
          label={tr("ui.homelab.startConnect")}
          description={tr("ui.homelab.startConnectHint")}
        >
          <Button
            variant="primary"
            testId="homelab-start-connect"
            anchor="homelab-wizard-entry"
            onclick={() => goto(creationHref("start"))}
          >
            <Server class="h-4 w-4" />
            {tr("ui.homelab.startConnectAction")}
          </Button>
        </SettingsRow>
        <SettingsRow
          label={tr("ui.homelab.startNew")}
          description={tr("ui.homelab.startNewHint")}
        >
          <Button
            variant="secondary"
            testId="homelab-start-new"
            onclick={() => goto(creationHref("start-new-server"))}
          >
            <Plus class="h-4 w-4" />
            {tr("ui.homelab.startNewAction")}
          </Button>
        </SettingsRow>
      </SettingsSection>
    </div>
  {/if}
</div>

{#if detailService}
  <ApplicationDetailSheet
    open
    onclose={closeServiceSheet}
    service={detailService}
    members={detailMembers}
    nodeName={detailNodeName}
    tracker={quickActions.tracker}
    actions={quickActions.sheetActionsFor(detailMembers)}
    bind:tab={detailTab}
  />
{/if}
