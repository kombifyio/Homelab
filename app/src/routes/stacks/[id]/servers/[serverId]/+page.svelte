<script lang="ts">
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import { tr, trParts, formatDateTime, stateLabel } from "#lib/i18n.svelte.js";
  import { serverRoleName } from "#lib/dashboard/homelab-model.js";
  import { page } from "$app/state";
  import { untrack } from "svelte";
  import { goto } from "$app/navigation";
  import { parseApiError } from "#lib/api/errors.js";
  import { isGatewayLoginRedirecting } from "#lib/auth/session-recovery.js";
  import { authHandler } from "#lib/stores/authHandler.svelte.js";
  import { useViewContextOverlay } from "#lib/stores/viewContext.svelte.js";
  import SessionRenewalPanel from "#lib/components/SessionRenewalPanel.svelte";
  import {
    getServerPortInventory,
    type ServerPortInventory,
  } from "#lib/api/port-inventory.js";
  import {
    getRuntimeLogs,
    streamRuntimeLogs,
    type RuntimeLogEntry,
  } from "#lib/api/runtime-logs.js";
  import {
    detachSelfOwnedServer,
    getCanonicalServer,
    heldByOwnHome,
    type CanonicalServer,
  } from "#lib/api/registry.js";
  import GuardBindingRepair from "#lib/components/guard/GuardBindingRepair.svelte";
  import ServerHomeCard from "#lib/components/server-home/ServerHomeCard.svelte";
  import ServerHomeReachSetting from "#lib/components/server-home/ServerHomeReachSetting.svelte";
  import { formatMetric } from "#lib/server-card-adapter.js";

  import {
    decommissionMonthlyRuntime,
    getStackServerDetails,
    getMonthlyRuntimeSSHInfo,
    reconnectMonthlyRuntime,
    resolveMonthlyRuntimeCustody,
    startMonthlyRuntime,
    stopMonthlyRuntime,
    type MonthlyRuntimeStatus,
    type StackServerAddress,
    type StackServerDetailsPayload,
    type StackServerEndpoint,
  } from "#lib/api/stacks.js";
  import { confirmInApp } from "#lib/dialogs/in-app-dialog.js";
  import { toast } from "#lib/stores/toast.js";
  import { isLegacyOrUnboundCustody } from "#lib/custody/server-custody.js";
  import {
    mergeServerDetailsPayload,
    retainServerDetailsSnapshot,
    serverDetailsIdentity,
  } from "#lib/server-details-snapshot.js";
  import {
    openServiceUrl,
    serviceCardLabels,
    serviceCardMeta,
    serviceCardName,
    serviceCardPlacement,
    serviceCardStatus,
  } from "#lib/service-card-adapter.js";
  import { ServiceCardCompact } from "@kombiverselabs/ui/service";
  import { EntityActionMenu, type EntityAction } from "@kombiverselabs/ui/entity";
  import {
    Button as LinkButton,
    Tabs,
    type TabItem,
  } from "@kombiverselabs/ui/primitives";
  import { EmptyState, ErrorState } from "@kombiverselabs/ui/states";
  import BrandLogoIcon from "#lib/components/BrandLogoIcon.svelte";
  import BrandLogoScope from "#lib/components/BrandLogoScope.svelte";
  import { brandDomainForTool } from "#lib/brand-logo.js";
  import Button from "#lib/components/ui/Button.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import {
    placeUseCasesHref,
    serverHistoryHref,
  } from "#lib/server-links.js";
  import ServerAccessActions from "#lib/components/server-access/ServerAccessActions.svelte";
  import ServerAgentCommands from "#lib/components/server-access/ServerAgentCommands.svelte";
  import ServerAgentActionsSetting from "#lib/components/server-access/ServerAgentActionsSetting.svelte";
  import ServerTerminalAccessSetting from "#lib/components/server-access/ServerTerminalAccessSetting.svelte";
  import { terminalFactsShown } from "#lib/components/server-access/terminal-facts.js";
  import { features } from "#lib/stores/features.js";
  import { fromStore } from "svelte/store";
  import ManagedRuntimeRecreatePanel from "#lib/components/managed-runtime/ManagedRuntimeRecreatePanel.svelte";
  import { serverRefusesSettings } from "#lib/api/guard.js";
  import GuardPanel from "#lib/components/guard/GuardPanel.svelte";
  import GuardBadge from "#lib/components/guard/GuardBadge.svelte";
  import ServerNetworkCard from "#lib/components/server-network/ServerNetworkCard.svelte";
  import ServerAvailabilityCard from "#lib/components/server-availability/ServerAvailabilityCard.svelte";
  import ServerLocationCard from "#lib/components/server-availability/ServerLocationCard.svelte";
  import StackKitOperatorPanel from "#lib/components/stackkit/StackKitOperatorPanel.svelte";
  import PrivilegedRouteDecision, { preselectedOption } from "#lib/components/stackkit/PrivilegedRouteDecision.svelte";
  import ServerMaintenanceCard from "#lib/components/server-maintenance/ServerMaintenanceCard.svelte";
  import DriveHealth from "#lib/components/monitoring/DriveHealth.svelte";
  import CopyKey from "#lib/components/server-drives/CopyKey.svelte";
  import ServerDrives from "#lib/components/server-drives/ServerDrives.svelte";
  import {
    Activity,
    ArrowLeft,
    CheckCircle2,
    ClipboardCheck,
    Gauge,
    HardDrive,
    ListChecks,
    Play,
    Plus,
    Server,
    TerminalSquare,
    RefreshCw,
    Settings2,
    ShieldCheck,
    Square,
    Trash2,
  } from "@lucide/svelte";

  const stackId = $derived(page.params.id);
  const serverId = $derived(page.params.serverId);

  let details = $state<StackServerDetailsPayload | null>(null);
  let canonicalServer = $state<CanonicalServer | null>(null);
  const bindingRepair = $derived(
    canonicalServer?.capabilities?.binding_repair?.required === true,
  );
  // The stored StackSpec holds settings this server's release refuses: either
  // Homelab prepared their correction or the server itself reported it.
  const settingsRefused = $derived(
    Boolean(details?.privileged_route_decision) ||
      serverRefusesSettings(canonicalServer),
  );
  let portInventory = $state<ServerPortInventory | null>(null);
  let portInventoryError = $state<string | null>(null);
  let loading = $state(true);
  let refreshing = $state(false);
  let driveRefreshKey = $state(0);
  let loadGeneration = 0;
  let loadedIdentity = "";
  let error = $state<string | null>(null);
  let sessionRenewalRequired = $state(false);
  let actionError = $state<string | null>(null);
  let showDecommissionConfirmation = $state(false);
  let showDetachConfirmation = $state(false);
  let showCustodyResolutionConfirmation = $state(false);
  let actionLoading = $state<
    "ssh" | "reconnect" | "start" | "stop" | "decommission" | "detach" | "resolve-custody" | null
  >(null);
  let lifecycleBusy = $state(false);
  let runtimeStatus = $state<MonthlyRuntimeStatus | null>(null);
  let runtimeLogs = $state<RuntimeLogEntry[]>([]);
  let runtimeLogsError = $state<string | null>(null);
  const SERVER_TABS = [
    "overview",
    "services",
    "ports",
    "checks",
    "logs",
    "settings",
  ] as const;
  type ServerTab = (typeof SERVER_TABS)[number];
  let activeTab = $state<ServerTab>("overview");
  // The owner's terminal switch is shown with the Guard terminal only.
  const featureFlags = fromStore(features.allFeatures);
  const terminalSettingShown = $derived(terminalFactsShown(featureFlags.current));
  const serverTabs = $derived<TabItem[]>(
    SERVER_TABS.map((id) => ({ id, label: tr(`serverPage.tab.${id}`) })),
  );
  // The server API decides which servers its owner may detach.
  let canDetachSelfOwnedServer = $derived(
    canonicalServer?.allowed_actions?.includes("detach") === true,
  );
  let isDecommissionedManagedRuntime = $derived(
    Boolean(
      managedLeaseId() &&
      details?.server.capabilities?.lifecycle_state === "decommissioned",
    ),
  );
  let isManagedRuntimeCleanupStarted = $derived(
    Boolean(
      managedLeaseId() &&
      ["decommissioning", "decommissioned"].includes(
        details?.server.capabilities?.lifecycle_state || "",
      ),
    ),
  );

  const copyKeyServerId = $derived(
    details?.server.server_id || canonicalServer?.id || serverId || "",
  );
  const modernCloudServer = $derived(
    (details?.stack.stackkit_id === "modern-homelab" ||
      details?.server.stackkit?.catalog_ref === "modern-homelab") &&
      (details?.server.hostname === "cloud-edge" ||
        canonicalServer?.environment_class === "cloud"),
  );

  // The server this page shows, for kombify Cloud's Companion: the canonical
  // id once known (the route can carry the agent's worker id), the name as a
  // label only.
  useViewContextOverlay(() => {
    const canonicalId =
      canonicalServer?.id || details?.server.server_id || serverId;
    if (!canonicalId) return null;
    return {
      subject: {
        resourceType: "server",
        resourceId: canonicalId,
        label: details?.server.hostname || canonicalServer?.name,
      },
      facts: { serverId: canonicalId, stackId },
    };
  });

  $effect(() => {
    if (stackId && serverId) {
      untrack(() => {
        void load();
      });
    }
  });

  $effect(() => {
    const agentId = details?.server.agent_id?.trim();
    const observedServerId = details?.server.id?.trim();
    if (activeTab !== "logs" || (!agentId && !observedServerId)) return;
    const logScope = { agentId, serverId: observedServerId };
    let active = true;
    const merge = (entries: RuntimeLogEntry[]) => {
      if (!active) return;
      const byKey = new Map(
        runtimeLogs.map((entry) => [runtimeLogKey(entry), entry]),
      );
      for (const entry of entries) byKey.set(runtimeLogKey(entry), entry);
      runtimeLogs = [...byKey.values()]
        .sort((a, b) => Date.parse(b.timestamp) - Date.parse(a.timestamp))
        .slice(0, 500);
      runtimeLogsError = null;
    };
    const refresh = async () => {
      try {
        merge(await getRuntimeLogs(logScope));
      } catch (err) {
        if (active) runtimeLogsError = parseApiError(err).message;
      }
    };
    void refresh();
    // The live stream delivers while it is connected; the read only fills
    // in while it is down, and never in a hidden tab.
    let streaming = false;
    const closeStream = streamRuntimeLogs(
      logScope,
      merge,
      () => {
        streaming = false;
        if (active) runtimeLogsError = tr("ui.stacksIdServersServerId.liveStreamReconnecting");
      },
      () => {
        streaming = true;
      },
    );
    const poll = window.setInterval(() => {
      if (streaming || document.visibilityState === "hidden") return;
      void refresh();
    }, 5_000);
    return () => {
      active = false;
      closeStream();
      window.clearInterval(poll);
    };
  });

  async function load() {
    if (!stackId || !serverId) return;
    driveRefreshKey++;
    const identity = serverDetailsIdentity(stackId, serverId);
    const mine = ++loadGeneration;
    const retain = retainServerDetailsSnapshot(
      details,
      loadedIdentity,
      stackId,
      serverId,
    );
    const current = () =>
      mine === loadGeneration &&
      serverDetailsIdentity(stackId, serverId) === identity;

    if (retain) {
      refreshing = true;
      loading = false;
    } else {
      details = null;
      canonicalServer = null;
      portInventory = null;
      portInventoryError = null;
      loading = true;
      refreshing = false;
    }
    error = null;
    sessionRenewalRequired = false;

    const detailsReq = getStackServerDetails(stackId, serverId).then((next) => {
      if (!current()) return;
      details = mergeServerDetailsPayload(details, next);
      loadedIdentity = identity;
    });
    const canonicalReq = getCanonicalServer(serverId)
      .then((next) => {
        if (!current()) return;
        canonicalServer = next;
      })
      .catch(() => {
        if (!current()) return;
        if (!retain) canonicalServer = null;
      });
    const portsReq = getServerPortInventory(serverId)
      .then((next) => {
        if (!current()) return;
        portInventory = next;
        portInventoryError = null;
      })
      .catch((err) => {
        if (!current()) return;
        if (!retain) portInventory = null;
        portInventoryError = parseApiError(err).message;
      });

    const [detailsSettled] = await Promise.allSettled([
      detailsReq,
      canonicalReq,
      portsReq,
    ]);
    if (!current()) return;
    if (detailsSettled.status === "rejected") {
      const parsed = parseApiError(detailsSettled.reason);
      if (isGatewayLoginRedirecting(detailsSettled.reason)) {
        loading = false;
        refreshing = false;
        return;
      }
      if (parsed.isAuthError) {
        const outcome = await authHandler.handleUnauthorized(
          () => load(),
          undefined,
          detailsSettled.reason,
        );
        if (outcome === "redirecting") {
          return;
        }
        if (outcome === "reauth_required") sessionRenewalRequired = true;
        loading = false;
        refreshing = false;
        return;
      }
      error = parsed.message;
    }
    loading = false;
    refreshing = false;
  }

  function managedLeaseId(): string {
    return details?.server.lease_id?.trim() || "";
  }

  function hasLegacyOrUnboundCustody(): boolean {
    return details ? isLegacyOrUnboundCustody(details.server) : false;
  }

  function persistedAccessContext(): {
    host: string;
    user: string;
    port: number;
  } {
    const caps = details?.server.capabilities;
    return {
      host:
        runtimeStatus?.ssh?.host ||
        caps?.runtime_ssh_host ||
        runtimeStatus?.status?.public_ip ||
        details?.server.ip ||
        "",
      user: runtimeStatus?.ssh?.user || caps?.runtime_ssh_user || "",
      port: runtimeStatus?.ssh?.port || caps?.runtime_ssh_port || 22,
    };
  }

  async function requestSSHInfo() {
    const leaseId = managedLeaseId();
    if (!leaseId) return;
    actionLoading = "ssh";
    actionError = null;
    try {
      runtimeStatus = await getMonthlyRuntimeSSHInfo(leaseId);
      await load();
    } catch (err) {
      const parsed = parseApiError(err);
      actionError = parsed.message || tr("ui.stacksIdServersServerId.couldNotLoadServerAccess");
    } finally {
      actionLoading = null;
    }
  }

  async function reconnectServer() {
    const leaseId = managedLeaseId();
    if (!leaseId) return;
    actionLoading = "reconnect";
    actionError = null;
    try {
      runtimeStatus = await reconnectMonthlyRuntime(leaseId);
      await load();
    } catch (err) {
      const parsed = parseApiError(err);
      actionError = parsed.message || tr("ui.stacksIdServersServerId.reconnectFailed");
    } finally {
      actionLoading = null;
    }
  }

  async function changePower(action: "start" | "stop") {
    const leaseId = managedLeaseId();
    if (!leaseId) return;
    if (
      action === "stop" &&
      !(await confirmInApp({
        title: tr("ui.stacksId.stopManagedServer"),
        message: tr("ui.stacksId.theServerShutsDownAnd"),
        confirmText: tr("ui.stacksId.stop"),
        tone: "danger",
      }))
    ) {
      return;
    }
    actionLoading = action;
    actionError = null;
    try {
      runtimeStatus =
        action === "start"
          ? await startMonthlyRuntime(leaseId)
          : await stopMonthlyRuntime(leaseId);
      toast.success(
        tr(action === "start" ? "stackDetail.toast.starting" : "stackDetail.toast.stopping"),
      );
      await load();
    } catch (err) {
      const parsed = parseApiError(err);
      actionError = parsed.message || tr("ui.stacksId.monthlyRuntimeActionFailed");
    } finally {
      actionLoading = null;
    }
  }

  async function decommissionServer() {
    const leaseId = managedLeaseId();
    if (!leaseId) return;
    actionLoading = "decommission";
    actionError = null;
    try {
      runtimeStatus = await decommissionMonthlyRuntime(leaseId);
      showDecommissionConfirmation = false;
      await load();
    } catch (err) {
      const parsed = parseApiError(err);
      actionError = parsed.message || tr("ui.stacksIdServersServerId.decommissionFailed");
    } finally {
      actionLoading = null;
    }
  }

  async function detachServer() {
    if (!serverId || !stackId || !canDetachSelfOwnedServer) return;
    actionLoading = "detach";
    actionError = null;
    try {
      await detachSelfOwnedServer(serverId);
      showDetachConfirmation = false;
      await goto("/dashboard");
    } catch (err) {
      const parsed = parseApiError(err);
      actionError = parsed.message || tr("ui.stacksIdServersServerId.serverDetachFailed");
    } finally {
      actionLoading = null;
    }
  }

  async function resolveCustody() {
    const leaseId = managedLeaseId();
    if (!leaseId || !hasLegacyOrUnboundCustody()) return;
    actionLoading = "resolve-custody";
    actionError = null;
    try {
      runtimeStatus = await resolveMonthlyRuntimeCustody(leaseId);
      showCustodyResolutionConfirmation = false;
      await load();
    } catch (err) {
      const parsed = parseApiError(err);
      actionError = parsed.message || tr("ui.stacksIdServersServerId.custodyResolutionFailed");
    } finally {
      actionLoading = null;
    }
  }

  function statusKind(status: string): "ok" | "warn" | "error" | "off" {
    switch (status) {
      case "healthy":
      case "running":
      case "passed":
      case "ok":
      case "present":
      case "consistent":
      case "reserved":
      case "active":
        return "ok";
      case "stale":
      case "pending":
      case "mutating":
      case "unknown":
        return "warn";
      case "offline":
      case "failed":
      case "error":
      case "degraded":
      case "missing":
      case "unexpected":
      case "uncertain":
        return "error";
      default:
        return "off";
    }
  }

  function formatStatus(status: string): string {
    return stateLabel(status);
  }

  function runtimeLogKey(entry: RuntimeLogEntry): string {
    return `${entry.timestamp}:${entry.source || ""}:${entry.job_id || ""}:${entry.message}`;
  }

  function runtimeLogLevelClass(level: string): string {
    if (level === "error") return "text-destructive";
    if (level === "warn") return "text-warning";
    return "text-muted-foreground";
  }

  function serverOSLabel(): string {
    const server = details?.server;
    if (!server) return `${tr("ui.serverCard.osUnknown")}/${tr("ui.serverCard.archUnknown")}`;
    const os = server.os?.trim() || tr("ui.serverCard.osUnknown");
    const version = server.os_version?.trim();
    const osWithVersion =
      version && !os.toLowerCase().includes(version.toLowerCase())
        ? `${os} ${version}`
        : os;
    return `${osWithVersion}/${server.arch?.trim() || tr("ui.serverCard.archUnknown")}`;
  }

  function serverAddresses(): StackServerAddress[] {
    const addresses = [...(details?.server.host_addresses || [])];
    const primary = details?.server.ip?.trim();
    if (primary && !addresses.some((address) => address.address === primary)) {
      addresses.unshift({
        address: primary,
        scope: "primary",
        provenance: details?.server.health.source ?? "",
      });
    }
    return addresses;
  }

  function stackKitName(): string {
    return (
      details?.server.stackkit?.name?.trim() ||
      details?.server.stackkit?.catalog_ref?.trim() ||
      "StackKit"
    );
  }

  function stackKitVariant(): string {
    const stackkit = details?.server.stackkit;
    if (!stackkit) return tr("ui.time.notReported");

    return (
      [
        stackkit.version,
        stackkit.mode ? stateLabel(stackkit.mode) : "",
        stackkit.context,
        stackkit.paas,
        stackkit.compute_tier,
      ]
        .map((part) => part?.trim())
        .filter(Boolean)
        .join(" · ") || tr("ui.time.notReported")
    );
  }

  function safeEndpointHref(endpoint: StackServerEndpoint): string | null {
    const health = endpoint.health?.trim().toLowerCase();
    if (health !== "healthy" && health !== "ok" && health !== "reachable") {
      return null;
    }
    try {
      const parsed = new URL(endpoint.url);
      return parsed.protocol === "http:" || parsed.protocol === "https:"
        ? endpoint.url
        : null;
    } catch {
      return null;
    }
  }

  function backHref(): string {
    return "/dashboard";
  }

  function setTab(tab: string) {
    const next = SERVER_TABS.find((id) => id === tab);
    if (next) activeTab = next;
  }

  // Disconnected as this page already reads it for access and drive health.
  const serverDisconnected = $derived(
    canonicalServer
      ? canonicalServer.connection.state === "offline" ||
          canonicalServer.connection.state === "revoked"
      : details?.server.status === "offline",
  );
  // The managed server's power state. Unknown stays actionable both ways: a
  // state the API did not report must never lock the person out.
  const powerState = $derived.by<"running" | "stopped" | "busy" | "unknown">(() => {
    if (runtimeStatus?.power?.status === "pending") return "busy";
    const raw = (
      runtimeStatus?.status?.state ||
      runtimeStatus?.observed_state ||
      runtimeStatus?.desired_state ||
      details?.server.capabilities?.lifecycle_state ||
      ""
    )
      .trim()
      .toLowerCase();
    if (["running", "active", "started", "on", "ready"].includes(raw)) return "running";
    if (["stopped", "off", "shutoff", "shutdown", "halted"].includes(raw)) return "stopped";
    return "unknown";
  });

  // This server's own actions: the one menu at the end of the title line, at
  // every width.
  const serverMenuActions = $derived.by<EntityAction[]>(() => {
    if (!details) return [];
    const busy = actionLoading !== null;
    const items: EntityAction[] = [];
    if (managedLeaseId()) {
      items.push({
        id: "access",
        label:
          actionLoading === "ssh"
            ? tr("ui.stacksIdServersServerId.checking")
            : tr("ui.stacksCreatingCreationLease.access"),
        icon: ShieldCheck,
        state: busy ? "disabled" : "ready",
        onSelect: () => void requestSSHInfo(),
      });
      if (serverDisconnected) {
        items.push({
          id: "reconnect",
          label:
            actionLoading === "reconnect"
              ? tr("ui.homelabDashboardPage.reconnecting")
              : tr("ui.homelabDashboardPage.reconnect"),
          icon: RefreshCw,
          state: busy ? "disabled" : "ready",
          onSelect: () => void reconnectServer(),
        });
      }
      items.push(
        {
          id: "start",
          label: tr("ui.stacksId.start"),
          icon: Play,
          state:
            busy || powerState === "busy" || powerState === "running"
              ? "disabled"
              : "ready",
          onSelect: () => void changePower("start"),
        },
        {
          id: "stop",
          label: tr("ui.stacksId.stop"),
          icon: Square,
          state:
            busy || powerState === "busy" || powerState === "stopped"
              ? "disabled"
              : "ready",
          onSelect: () => void changePower("stop"),
        },
      );
    }
    if (canonicalServer?.id && !heldByOwnHome(canonicalServer)) {
      items.push({
        id: "add-use-cases",
        label: tr("layout.addUseCases.entry"),
        icon: Plus,
        href: placeUseCasesHref(canonicalServer.id),
      });
    }
    const historyId = canonicalServer?.id || details.server.server_id;
    if (historyId) {
      items.push({
        id: "history",
        label: tr("serverPage.historyLink"),
        icon: Activity,
        href: serverHistoryHref(historyId),
      });
    }
    return items;
  });
</script>

<svelte:head>
  <title>{tr("ui.stacksIdServersServerId.serverDetailsKombifyHomelab")}</title>
</svelte:head>

<div
  class="mx-auto max-w-7xl p-6 md:p-8"
  data-testid="server-details-page"
  aria-busy={loading || refreshing}
>
  <LinkButton variant="ghost" class="mb-6" href={backHref()}>
    <ArrowLeft class="h-4 w-4 rtl:rotate-180" />
    {tr("ui.stacksIdServersServerId.backToOperations")}
  </LinkButton>

  {#if loading && !details}
    <LoadingNote
      label={tr("ui.stacksIdServersServerId.loadingServerDetails")}
      testid="server-details-loading-state"
    />
  {:else if sessionRenewalRequired && !details}
    <SessionRenewalPanel onRenewed={() => load()} />
  {:else if error && !details}
    <ErrorCallout
      testId="server-details-error"
      message={tr("serverPage.loadError")}
      details={error}
      onRetry={() => void load()}
      retrying={loading}
    />
  {:else if details}
    {#if error}
      <ErrorCallout
        class="mb-6"
        testId="server-details-refresh-error"
        tone="warning"
        message={tr("serverPage.refreshError")}
        details={error}
        onRetry={() => void load()}
        retrying={refreshing}
      />
    {/if}
    <Tabs
      tabs={serverTabs}
      value={activeTab}
      onchange={setTab}
      label={tr("ui.stacksIdServersServerId.serverDetailSections")}
      testId="server-tab"
      class="server-details-tabs"
    >
      {#snippet panel(tab)}
        {#if details}
          {#if tab === "overview"}
            <header data-kx="plate" class="mb-6 p-5">
              <div
                class="flex flex-col gap-4 md:flex-row md:items-start md:justify-between"
              >
                <div class="min-w-0">
                  <div class="mb-2 flex flex-wrap items-center gap-2">
                    <span
                      data-kx="status"
                      data-status={bindingRepair ? "warn" : statusKind(details.server.health.state)}
                      class="inline-flex items-center rounded-full px-2.5 py-0.5 text-xs font-medium"
                    >
                      {bindingRepair ? tr("guard.repair.title") : formatStatus(details.server.health.state)}
                    </span>
                    <span
                      data-kx="tag"
                      class="inline-flex items-center rounded-full px-2.5 py-0.5 text-xs font-medium"
                      >{serverRoleName(details.server.role)}</span
                    >
                    <span
                      data-kx="tag"
                      class="inline-flex items-center rounded-full px-2.5 py-0.5 text-xs font-medium"
                    >
                      {stateLabel(details.server.assignment)}
                    </span>
                    <GuardBadge
                      {settingsRefused}
                      server={canonicalServer}
                      capabilities={details.server.capabilities}
                    />
                  </div>
                  <div class="flex items-center justify-between gap-2">
                    <h1 class="min-w-0 truncate text-2xl font-semibold text-foreground">
                      {details.server.hostname}
                    </h1>
                    <div class="shrink-0" data-testid="server-actions-menu">
                      <EntityActionMenu
                        actions={serverMenuActions}
                        label={tr("ui.stacksIdServersServerId.moreActions", {
                          name: details.server.hostname || serverId || "",
                        })}
                        size={40}
                      />
                    </div>
                  </div>
                  <p class="mt-1 text-sm text-muted-foreground">
                    {serverOSLabel()}
                    - {details.server.ip || tr("serverPage.noIp")}
                  </p>
                  {#if canonicalServer?.health.reason_code === "application_down"}
                    <a
                      class="mt-2 inline-block text-sm text-foreground underline underline-offset-4"
                      href="/services"
                      data-testid="server-application-down"
                      >{tr("ui.serverDetail.applicationDown")}</a
                    >
                  {/if}
                </div>
              </div>
            </header>

            {#if bindingRepair && canonicalServer}
              <div class="mb-6">
                <GuardBindingRepair serverId={canonicalServer.id} />
              </div>
            {/if}

            {#if settingsRefused}
              <div class="mb-6">
                <PrivilegedRouteDecision
                  stackId={stackId || ""}
                  stackName={details.stack.name}
                  stackStatus={details.stack.status || details.stack.state || ""}
                  leaseId={managedLeaseId()}
                  decision={details.privileged_route_decision}
                  onChanged={() => load()}
                />
              </div>
            {/if}

            {#if canonicalServer?.home}
              <div class="mb-6">
                <ServerHomeCard
                  server={canonicalServer}
                  onChanged={() => load()}
                />
              </div>
            {/if}

            <div class="mb-6 grid gap-3 sm:grid-cols-2 xl:grid-cols-4">
              <div data-kx="plate" class="p-4">
                <div class="mb-3 flex items-center justify-between">
                  <span class="text-sm text-muted-foreground">CPU</span>
                  <Gauge class="h-4 w-4 text-primary" />
                </div>
                <p class="text-2xl font-semibold text-foreground">
                  {formatMetric(details.health.cpu_percent)}
                </p>
              </div>
              <div data-kx="plate" class="p-4">
                <div class="mb-3 flex items-center justify-between">
                  <span class="text-sm text-muted-foreground">{tr("ui.stacksIdServersServerId.memory")}</span>
                  <Server class="h-4 w-4 text-success" />
                </div>
                <p class="text-2xl font-semibold text-foreground">
                  {formatMetric(details.health.memory_percent)}
                </p>
              </div>
              <div data-kx="plate" class="p-4">
                <div class="mb-3 flex items-center justify-between">
                  <span class="text-sm text-muted-foreground">{tr("ui.stacksIdServersServerId.disk")}</span>
                  <HardDrive class="h-4 w-4 text-info" />
                </div>
                <p class="text-2xl font-semibold text-foreground">
                  {formatMetric(details.health.disk_percent)}
                </p>
              </div>
              <div data-kx="plate" class="p-4">
                <div class="mb-3 flex items-center justify-between">
                  <span class="text-sm text-muted-foreground">{tr("ui.stacksIdServersServerId.preChecks")}</span>
                  <ListChecks class="h-4 w-4 text-warning" />
                </div>
                <p class="text-2xl font-semibold text-foreground">
                  {details.checks.length}
                </p>
              </div>
            </div>
          {/if}

          {#if actionError}
            <ErrorCallout class="mb-6" message={actionError} />
          {/if}

          {#if tab === "overview"}
            <DriveHealth
              serverId={serverId || ""}
              refreshKey={driveRefreshKey}
              disconnected={canonicalServer?.connection.state === "offline" ||
                canonicalServer?.connection.state === "revoked"}
            />
            <ServerDrives
              serverId={serverId || ""}
              stackId={stackId || ""}
              refreshKey={driveRefreshKey}
            />
            <CopyKey
              stackId={stackId || ""}
              serverId={copyKeyServerId}
              cloud={modernCloudServer}
              refreshKey={driveRefreshKey}
            />
            <GuardPanel
              server={canonicalServer}
              capabilities={details.server.capabilities}
              serverName={details.server.hostname}
              stackId={stackId}
              agentId={details.server.agent_id}
              canDetach={canDetachSelfOwnedServer}
              {settingsRefused}
              onChanged={() => load()}
              onDetached={() => goto("/dashboard")}
            />
            <div class="mb-6">
              <ServerNetworkCard
                serverId={serverId || ""}
                unreachable={canonicalServer?.connection.state === "stale" ||
                  canonicalServer?.connection.state === "offline"}
              />
            </div>
            {#if canonicalServer && !managedLeaseId() && canonicalServer.offering !== "managed_vps" && canonicalServer.offering !== "substrate_vm"}
              <div class="mb-6">
                <ServerLocationCard
                  serverId={canonicalServer.id}
                  environmentClass={canonicalServer.environment_class}
                  onChanged={() => void load()}
                />
              </div>
            {/if}
            <div class="mb-6">
              <ServerAvailabilityCard serverId={serverId || ""} />
            </div>
          {/if}

          {#if tab === "overview"}
            {#if canonicalServer}
              <div class="mb-6">
                {#key canonicalServer.id}
                  <ServerMaintenanceCard
                    serverId={canonicalServer.id}
                    serverName={canonicalServer.name || details.server.hostname}
                    allowedActions={canonicalServer.allowed_actions || []}
                    disabled={actionLoading !== null || lifecycleBusy}
                    onChanged={() => void load()}
                  />
                {/key}
              </div>
            {/if}
            {@const access = persistedAccessContext()}
            <section class="grid gap-6 lg:grid-cols-2">
              <div data-kx="plate" class="p-5">
                <div class="mb-4 flex items-center gap-2">
                  <ShieldCheck class="h-5 w-5 text-primary" />
                  <h2 class="text-lg font-semibold text-foreground">{tr("ui.stacksCreatingCreationLease.access")}</h2>
                </div>
                <ServerAccessActions
                  serverId={serverId || ""}
                  serverName={details.server.hostname || serverId || tr("ui.servicesApplicationId.server")}
                  unavailable={canonicalServer?.connection.state === "offline" ||
                    canonicalServer?.connection.state === "revoked"}
                  unavailableReason={canonicalServer
                    ? tr("ui.serverDetail.connectionState", {
                      state: formatStatus(canonicalServer.connection.state),
                    })
                    : tr("ui.stacksIdServersServerId.canonicalServerAccessIsNot")}
                />
                {#if managedLeaseId()}
                  <dl class="grid grid-cols-2 gap-3 text-sm">
                    <div class="rounded-lg bg-muted/40 p-3">
                      <dt class="text-muted-foreground">{tr("ui.stacksCreatingCreationLease.host")}</dt>
                      <dd class="mt-1 break-all font-mono text-foreground">
                        {access.host || stateLabel("pending")}
                      </dd>
                    </div>
                    <div class="rounded-lg bg-muted/40 p-3">
                      <dt class="text-muted-foreground">SSH</dt>
                      <dd class="mt-1 font-mono text-foreground">
                        {#if access.user && access.host}
                          {access.user}@{access.host}:{access.port}
                        {:else}
                          {stateLabel("pending")}
                        {/if}
                      </dd>
                    </div>
                  </dl>
                  <p class="mt-3 text-sm text-muted-foreground">
                    {tr("ui.stacksIdServersServerId.managedRuntimeLeaseContext")}
                  </p>
                {:else}
                  <p class="text-sm text-muted-foreground">
                    {tr("ui.stacksIdServersServerId.thisServerIsRegisteredThrough")}
                  </p>
                {/if}
              </div>

              <div data-kx="plate" class="p-5">
                <div class="mb-4 flex items-center gap-2">
                  <Server class="h-5 w-5 text-primary" />
                  <h2 class="text-lg font-semibold text-foreground">{tr("ui.stacksIdServersServerId.metadata")}</h2>
                </div>
                <dl class="grid grid-cols-2 gap-3 text-sm">
                  <div class="rounded-lg bg-muted/40 p-3">
                    <dt class="text-muted-foreground">{tr("ui.stacksIdServersServerId.agentId")}</dt>
                    <dd class="mt-1 break-all font-mono text-foreground">
                      {details.server.agent_id}
                    </dd>
                  </div>
                  <div class="rounded-lg bg-muted/40 p-3">
                    <dt class="text-muted-foreground">{tr("ui.stacksIdServersServerId.lastSeen")}</dt>
                    <dd class="mt-1 text-foreground">
                      {details.server.last_seen
                        ? formatDateTime(details.server.last_seen)
                        : stateLabel("unknown")}
                    </dd>
                  </div>
                  <div class="rounded-lg bg-muted/40 p-3">
                    <dt class="text-muted-foreground">{tr("ui.stacksIdServersServerId.cpuCores")}</dt>
                    <dd class="mt-1 text-foreground">
                      {details.server.capabilities.cpu_cores || stateLabel("unknown")}
                    </dd>
                  </div>
                  <div class="rounded-lg bg-muted/40 p-3">
                    <dt class="text-muted-foreground">RAM</dt>
                    <dd class="mt-1 text-foreground">
                      {details.server.capabilities.ram_mb
                        ? `${details.server.capabilities.ram_mb} MB`
                        : stateLabel("unknown")}
                    </dd>
                  </div>
                  <div class="rounded-lg bg-muted/40 p-3">
                    <dt class="text-muted-foreground">Docker</dt>
                    <dd class="mt-1 text-foreground">
                      {details.server.capabilities.docker_version || stateLabel("unknown")}
                    </dd>
                  </div>
                  <div class="rounded-lg bg-muted/40 p-3">
                    <dt class="text-muted-foreground">{tr("ui.stacksCreatingCreationLease.provider")}</dt>
                    <dd class="mt-1 text-foreground">
                      {details.server.capabilities.provider || stateLabel("unknown")}
                    </dd>
                  </div>
                  <div class="rounded-lg bg-muted/40 p-3">
                    <dt class="text-muted-foreground">{tr("ui.stacksIdServersServerId.operatingSystem")}</dt>
                    <dd class="mt-1 text-foreground">
                      {details.server.os || stateLabel("unknown")}
                      {details.server.os_version
                        ? ` ${details.server.os_version}`
                        : ""}
                    </dd>
                  </div>
                  <div class="rounded-lg bg-muted/40 p-3">
                    <dt class="text-muted-foreground">{tr("ui.stacksIdServersServerId.architecture")}</dt>
                    <dd class="mt-1 text-foreground">
                      {details.server.arch || stateLabel("unknown")}
                    </dd>
                  </div>
                </dl>
              </div>

              <StackKitOperatorPanel server={canonicalServer} stackId={stackId || ""} agentId={details.server.agent_id || ""} storedSpec={details.stack_spec} correctedSpec={preselectedOption(details.privileged_route_decision)?.candidate_spec} disabled={actionLoading !== null} onBusy={(busy) => lifecycleBusy = busy} onChanged={() => load()} />

              <div data-kx="plate" class="p-5" data-testid="server-stackkit-details">
                <div class="mb-4 flex items-center justify-between gap-2">
                  <div class="flex items-center gap-2">
                    <ClipboardCheck class="h-5 w-5 text-primary" />
                    <h2 class="text-lg font-semibold text-foreground">StackKit</h2>
                  </div>
                  {#if details.server.stackkit}
                    <span
                      data-kx="status"
                      data-status={statusKind(details.server.stackkit.state)}
                      class="inline-flex items-center rounded-full px-2.5 py-0.5 text-xs font-medium"
                    >
                      {formatStatus(details.server.stackkit.state)}
                    </span>
                  {/if}
                </div>
                {#if details.server.stackkit}
                  <p class="font-medium text-foreground">{stackKitName()}</p>
                  <p class="mt-1 text-sm text-muted-foreground">
                    {stackKitVariant()}
                  </p>
                  <p class="mt-4 text-xs text-muted-foreground">
                    {tr("ui.serverDetail.evidence", { sources: details.server.stackkit.sources.length ? details.server.stackkit.sources.join(", ") : tr("ui.serverDetail.sourceNotReported") })}
                  </p>
                  {#if details.server.stackkit.state !== "observed"}
                    <p
                      class="mt-3 rounded-lg border border-warning/30 bg-warning/10 p-3 text-sm text-muted-foreground"
                    >
                      {tr("ui.stacksIdServersServerId.thisIsConfiguredStackkitIntent")}
                    </p>
                  {/if}
                {:else}
                  <p class="text-sm text-muted-foreground">
                    {tr("ui.stacksIdServersServerId.noStackkitDeploymentEvidenceHas")}
                  </p>
                {/if}
              </div>

              <div data-kx="plate" class="p-5" data-testid="server-network-details">
                <div class="mb-4 flex items-center gap-2">
                  <Server class="h-5 w-5 text-primary" />
                  <h2 class="text-lg font-semibold text-foreground">
                    {tr("ui.stacksIdServersServerId.addressesDomains")}
                  </h2>
                </div>
                {#if serverAddresses().length}
                  <div class="space-y-2">
                    {#each serverAddresses() as address (`${address.scope}:${address.address}`)}
                      <div class="rounded-lg bg-muted/40 p-3 text-sm">
                        <div
                          class="flex flex-wrap items-center justify-between gap-2"
                        >
                          <span class="break-all font-mono text-foreground">
                            {address.address}
                          </span>
                          <span
                            data-kx="tag"
                            class="inline-flex items-center rounded-full px-2.5 py-0.5 text-xs font-medium"
                          >
                            {address.scope ? stateLabel(address.scope) : tr("network.address")}
                          </span>
                        </div>
                        <p class="mt-1 text-xs text-muted-foreground">
                          {address.provenance ? stateLabel(address.provenance) : tr("ui.time.notReported")}
                        </p>
                      </div>
                    {/each}
                  </div>
                {:else}
                  <p class="text-sm text-muted-foreground">
                    {tr("ui.stacksIdServersServerId.noHostAddressHasBeen")}
                  </p>
                {/if}
                <div class="mt-4 flex flex-wrap gap-2" data-testid="server-domains">
                  {#each details.server.domains || [] as domain (domain)}
                    <span
                      data-kx="tag"
                      class="inline-flex items-center rounded-full px-2.5 py-0.5 text-xs font-medium break-all"
                      >{domain}</span
                    >
                  {:else}
                    <span class="text-sm text-muted-foreground">
                      {tr("ui.stacksIdServersServerId.noServiceDomainsReported")}
                    </span>
                  {/each}
                </div>
              </div>

              <div
                data-kx="plate"
                class="p-5 lg:col-span-2"
                data-testid="server-service-endpoints"
              >
                <div class="mb-4 flex items-center gap-2">
                  <Activity class="h-5 w-5 text-info" />
                  <h2 class="text-lg font-semibold text-foreground">
                    {tr("ui.stacksIdServersServerId.serviceEndpoints")}
                  </h2>
                </div>
                {#if details.server.service_endpoints?.length}
                  <div class="grid gap-3 md:grid-cols-2">
                    {#each details.server.service_endpoints as endpoint (endpoint.url)}
                      {@const href = safeEndpointHref(endpoint)}
                      <div class="min-w-0 rounded-lg bg-muted/40 p-3 text-sm">
                        <div
                          class="flex flex-wrap items-center justify-between gap-2"
                        >
                          <p class="font-medium text-foreground">
                            {endpoint.name || endpoint.service_key || tr("ui.services.service")}
                          </p>
                          <span
                            data-kx="status"
                            data-status={statusKind(endpoint.health || "unknown")}
                            class="inline-flex items-center rounded-full px-2.5 py-0.5 text-xs font-medium"
                          >
                            {formatStatus(endpoint.health || "unknown")}
                          </span>
                        </div>
                        {#if href}
                          <a
                            class="mt-2 block truncate font-mono text-primary underline-offset-4 hover:underline"
                            {href}
                            target="_blank"
                            rel="noopener noreferrer"
                            title={endpoint.url}
                          >
                            {endpoint.url}
                          </a>
                        {:else}
                          <p class="mt-2 break-all font-mono text-muted-foreground">
                            {endpoint.url}
                          </p>
                        {/if}
                        <p class="mt-2 text-xs text-muted-foreground">
                          {stateLabel(endpoint.visibility)} · {stateLabel(
                            endpoint.provenance || endpoint.source,
                          )}
                        </p>
                      </div>
                    {/each}
                  </div>
                {:else}
                  <p class="text-sm text-muted-foreground">
                    {tr("ui.stacksIdServersServerId.noObservedServiceEndpointsHave")}
                  </p>
                {/if}
              </div>

              <div data-kx="plate" class="p-5">
                <div class="mb-4 flex items-center gap-2">
                  <CheckCircle2 class="h-5 w-5 text-success" />
                  <h2 class="text-lg font-semibold text-foreground">{tr("ui.services.health")}</h2>
                </div>
                <p class="text-sm text-muted-foreground">
                  {tr("ui.serverDetail.healthSource", { source: details.health.source, backend: details.monitoring.queryBackend })}
                </p>
                {#if details.health.notes?.length}
                  <div class="mt-4 space-y-2">
                    {#each details.health.notes as note (note)}
                      <p
                        class="rounded-lg bg-muted/40 p-3 text-sm text-muted-foreground"
                      >
                        {note}
                      </p>
                    {/each}
                  </div>
                {/if}
              </div>
            </section>
          {:else if tab === "services"}
            <!-- Boxless section (operator direction 2026-08-19) -->
            <section>
              <div class="mb-4 flex items-center gap-2">
                <ClipboardCheck class="h-5 w-5 text-info" />
                <h2 class="text-lg font-semibold text-foreground">{tr("ui.services.services")}</h2>
              </div>
              {#if details.services.length === 0}
                <EmptyState
                  size="inline"
                  title={tr("ui.stacksIdServersServerId.noServicePlacementIsRecorded")}
                />
              {:else}
                <div class="grid gap-2 md:grid-cols-2">
                  {#each details.services as service (service.id || service.name)}
                    <BrandLogoScope
                      domain={brandDomainForTool(
                        service.name,
                        service.display_name,
                        service.type,
                      )}
                    >
                      <ServiceCardCompact
                        name={serviceCardName(service)}
                        meta={serviceCardMeta(service)}
                        icon={BrandLogoIcon}
                        placement={serviceCardPlacement(service)}
                        status={serviceCardStatus(service)}
                        showGrip={false}
                        labels={serviceCardLabels()}
                        onOpen={service.url
                          ? () => openServiceUrl(service)
                          : undefined}
                      />
                    </BrandLogoScope>
                  {/each}
                </div>
              {/if}
            </section>
          {:else if tab === "ports"}
            <section id="port-inventory" data-testid="server-port-inventory">
              <div class="mb-4 flex flex-wrap items-start justify-between gap-3">
                <div>
                  <div class="flex items-center gap-2">
                    <Activity class="h-5 w-5 text-info" />
                    <h2 class="text-lg font-semibold text-foreground">
                      {tr("ui.stacksIdServersServerId.portAllocations")}
                    </h2>
                  </div>
                  <p class="mt-1 text-sm text-muted-foreground">
                    {tr("ui.stacksIdServersServerId.desiredListenersDurableReservationsAnd")}
                  </p>
                </div>
                {#if portInventory?.observed_at}
                  <p class="text-xs text-muted-foreground">
                    {tr("ui.serverDetail.observedAt", { time: formatDateTime(portInventory.observed_at) })}
                  </p>
                {/if}
              </div>

              {#if portInventoryError}
                <ErrorState
                  size="inline"
                  title={tr("ui.stacksIdServersServerId.portInventoryIsNotAvailable")}
                  description={portInventoryError}
                >
                  {#snippet actions()}
                    <Button
                      variant="secondary"
                      onclick={() => void load()}
                      disabled={refreshing}
                    >
                      <RefreshCw class="h-4 w-4 {refreshing ? 'animate-spin' : ''}" />
                      {refreshing ? tr("ui.monitoring.refreshing") : tr("ui.homelabDashboardPage.refresh")}
                    </Button>
                  {/snippet}
                </ErrorState>
              {:else if !portInventory || portInventory.allocations.length === 0}
                <EmptyState
                  size="inline"
                  title={portInventory?.observed_at
                    ? portInventory.listeners_complete
                      ? tr("ui.stacksIdServersServerId.noPortAllocationsRecorded")
                      : tr("ui.stacksIdServersServerId.portEvidenceIsPartial")
                    : tr("ui.stacksIdServersServerId.noPortEvidenceYet")}
                  description={portInventory?.observed_at
                    ? portInventory.listeners_complete
                      ? tr("ui.stacksIdServersServerId.noCompilerDeclaredReservationOr")
                      : tr("ui.stacksIdServersServerId.noDesiredListenerIsReserved")
                    : tr("ui.stacksIdServersServerId.noDesiredListenerIsReserved2")}
                />
              {:else}
                <div class="overflow-x-auto rounded-lg border border-border">
                  <table class="w-full min-w-[760px] text-start text-sm">
                    <thead
                      class="bg-muted/40 text-xs uppercase tracking-wide text-muted-foreground"
                    >
                      <tr>
                        <th class="px-4 py-3 font-medium">{tr("ui.stacksIdServersServerId.listener")}</th>
                        <th class="px-4 py-3 font-medium">{tr("ui.stacksIdServersServerId.intent")}</th>
                        <th class="px-4 py-3 font-medium">{tr("ui.stacksIdServersServerId.reservation")}</th>
                        <th class="px-4 py-3 font-medium">{tr("ui.services.observed")}</th>
                        <th class="px-4 py-3 font-medium">{tr("ui.stacksIdServersServerId.exposed")}</th>
                        <th class="px-4 py-3 font-medium">{tr("ui.stacksIdServersServerId.drift")}</th>
                      </tr>
                    </thead>
                    <tbody class="divide-y divide-border">
                      {#each portInventory.allocations as allocation (allocation.id)}
                        <tr class="bg-background/30 align-top">
                          <td class="px-4 py-3">
                            <p class="font-mono font-medium text-foreground">
                              {allocation.bind_address}:{allocation.port}/{allocation.transport}
                            </p>
                            <p class="mt-1 text-xs text-muted-foreground">
                              {allocation.node_ref ||
                                (allocation.desired
                                  ? tr("serverPage.primaryServer")
                                  : tr("serverPage.runtimeOnly"))}
                            </p>
                          </td>
                          <td class="px-4 py-3 text-foreground">
                            <p>
                              {allocation.desired
                                ? formatStatus(allocation.exposure)
                                : tr("ui.stacksIdServersServerId.notDeclared")}
                            </p>
                            {#if allocation.kit_deployment_id}
                              <p
                                class="mt-1 max-w-40 truncate text-xs text-muted-foreground"
                                title={allocation.kit_deployment_id}
                              >
                                {allocation.kit_deployment_id}
                              </p>
                            {/if}
                          </td>
                          <td class="px-4 py-3">
                            <span
                              data-kx="status"
                              data-status={statusKind(
                                allocation.claim_state ||
                                  allocation.reservation_state ||
                                  "unknown",
                              )}
                              class="inline-flex rounded-full px-2.5 py-0.5 text-xs font-medium"
                            >
                              {formatStatus(
                                allocation.claim_state ||
                                  allocation.reservation_state ||
                                  "unknown",
                              )}
                            </span>
                          </td>
                          <td class="px-4 py-3">
                            <span
                              data-kx="status"
                              data-status={statusKind(allocation.observed_state)}
                              class="inline-flex rounded-full px-2.5 py-0.5 text-xs font-medium"
                            >
                              {formatStatus(allocation.observed_state)}
                            </span>
                          </td>
                          <td class="px-4 py-3">
                            <span
                              data-kx="status"
                              data-status={statusKind(allocation.exposed_state)}
                              class="inline-flex rounded-full px-2.5 py-0.5 text-xs font-medium"
                            >
                              {formatStatus(allocation.exposed_state)}
                            </span>
                          </td>
                          <td class="px-4 py-3">
                            <span
                              data-kx="status"
                              data-status={statusKind(allocation.drift_state)}
                              class="inline-flex rounded-full px-2.5 py-0.5 text-xs font-medium"
                            >
                              {formatStatus(allocation.drift_state)}
                            </span>
                          </td>
                        </tr>
                      {/each}
                    </tbody>
                  </table>
                </div>
                {#if !portInventory.listeners_complete || !portInventory.exposures_complete}
                  <p class="mt-3 text-sm text-muted-foreground">
                    {tr("ui.stacksIdServersServerId.runtimeEvidenceIsPartialUnknown")}
                  </p>
                {/if}
              {/if}
            </section>
          {:else if tab === "checks"}
            <!-- Boxless section (operator direction 2026-08-19) -->
            <section>
              <div class="mb-4 flex items-center gap-2">
                <ListChecks class="h-5 w-5 text-warning" />
                <h2 class="text-lg font-semibold text-foreground">{tr("ui.stacksIdServersServerId.checks")}</h2>
              </div>
              {#if details.checks.length === 0}
                <EmptyState
                  size="inline"
                  title={tr("ui.stacksIdServersServerId.noPreCheckResultIs")}
                />
              {:else}
                <div class="space-y-3">
                  {#each details.checks as check (check.id)}
                    <div class="rounded-lg border border-border bg-background/40 p-3">
                      <div class="flex flex-wrap items-center justify-between gap-2">
                        <p class="font-medium text-foreground">{check.check_type}</p>
                        <span
                          data-kx="status"
                          data-status={statusKind(check.status)}
                          class="inline-flex items-center rounded-full px-2.5 py-0.5 text-xs font-medium"
                          >{formatStatus(check.status)}</span
                        >
                      </div>
                      {#if check.message}
                        <p class="mt-1 text-sm text-muted-foreground">
                          {check.message}
                        </p>
                      {/if}
                    </div>
                  {/each}
                </div>
              {/if}
            </section>
          {:else if tab === "logs"}
            <!-- Boxless section (operator direction 2026-08-19) -->
            <section>
              <div class="mb-4 flex items-center gap-2">
                <TerminalSquare class="h-5 w-5 text-primary" />
                <h2 class="text-lg font-semibold text-foreground">{tr("ui.stacksIdServersServerId.logs")}</h2>
              </div>
              {#if stackId && serverId}
                <ServerAgentCommands
                  serverId={canonicalServer?.id ||
                    details.server.server_id ||
                    serverId}
                  {stackId}
                />
              {/if}
              {#if runtimeLogsError}
                <p class="mb-3 text-sm text-warning">{runtimeLogsError}</p>
              {/if}
              {#if runtimeLogs.length > 0}
                <div
                  class="mb-5 max-h-[32rem] space-y-2 overflow-y-auto font-mono text-xs"
                  data-testid="runtime-live-logs"
                >
                  {#each runtimeLogs as log (runtimeLogKey(log))}
                    <div class="rounded-lg border border-border bg-background/60 p-3">
                      <div class="flex flex-wrap items-center justify-between gap-2">
                        <span class={runtimeLogLevelClass(log.level)}
                          >{log.level.toUpperCase()} · {log.source || "runtime"}</span
                        >
                        <span class="text-muted-foreground"
                          >{formatDateTime(log.timestamp)}</span
                        >
                      </div>
                      <p class="mt-1 whitespace-pre-wrap break-words text-foreground">
                        {log.message}
                      </p>
                      {#if log.job_id}
                        <p class="mt-1 text-muted-foreground">{tr("ui.serverDetail.jobLabel", { id: log.job_id })}</p>
                      {/if}
                    </div>
                  {/each}
                </div>
              {:else if details.logs.length === 0}
                <EmptyState
                  size="inline"
                  title={tr("ui.stacksIdServersServerId.noServerInstallerOrStackkits")}
                />
              {/if}
              {#if details.logs.length > 0}
                <h3 class="mb-2 text-sm font-medium text-muted-foreground">
                  {tr("ui.stacksIdServersServerId.activityHistory")}
                </h3>
                <div class="space-y-2">
                  {#each details.logs as log (log.id || `${log.created}-${log.action}`)}
                    <div class="rounded-lg bg-muted/40 p-3 text-sm">
                      <div class="flex items-center justify-between gap-3">
                        <p class="font-medium text-foreground">{log.action}</p>
                        <span class="text-xs text-muted-foreground">
                          {String(log.created || "")}
                        </span>
                      </div>
                      <p class="mt-1 text-muted-foreground">
                        {String(log.details || "")}
                      </p>
                    </div>
                  {/each}
                </div>
              {/if}
            </section>
          {:else}
            <section
              class="space-y-6"
              aria-labelledby="server-settings-heading"
              data-testid="server-settings-panel"
            >
              <!-- Boxless heading block (operator direction 2026-08-19) -->
              <div>
                <div class="flex items-center gap-2">
                  <Settings2 class="h-5 w-5 text-primary" />
                  <h1
                    id="server-settings-heading"
                    class="text-lg font-semibold text-foreground"
                  >
                    {tr("ui.stacksIdServersServerId.serverSettings")}
                  </h1>
                </div>
                <p class="mt-2 text-sm text-muted-foreground">
                  {tr("ui.stacksIdServersServerId.manageSettingsThatAffectThis")}
                </p>
              </div>

              {#if serverId}
                <div>
                  <ServerHomeReachSetting
                    serverId={canonicalServer?.id ||
                      details.server.server_id ||
                      serverId}
                    homelabName={details.stack.name || ""}
                    onChanged={() => void load()}
                  />
                  <ServerTerminalAccessSetting
                    {serverId}
                    factsShown={terminalSettingShown}
                  />
                  <!-- The switch is stored on the canonical server; the route can carry the agent's worker id. -->
                  <ServerAgentActionsSetting
                    serverId={canonicalServer?.id ||
                      details.server.server_id ||
                      serverId}
                  />
                </div>
              {/if}

              {#if isManagedRuntimeCleanupStarted && managedLeaseId()}
                <ManagedRuntimeRecreatePanel
                  stackId={stackId || ""}
                  leaseId={managedLeaseId()}
                  serverName={details.server.hostname}
                />
              {/if}

              <div
                class="rounded-lg border border-destructive/40 bg-destructive/5 p-5"
                data-testid="server-danger-zone"
              >
                <div class="flex items-start gap-3">
                  <Trash2 class="mt-0.5 h-5 w-5 shrink-0 text-destructive" />
                  <div class="min-w-0 flex-1">
                    {#if managedLeaseId()}
                      {#if isManagedRuntimeCleanupStarted}
                        <h2 class="text-lg font-semibold text-foreground">
                          {isDecommissionedManagedRuntime
                            ? tr("ui.stacksIdServersServerId.serverGenerationDecommissioned")
                            : tr("ui.stacksIdServersServerId.serverCleanupInProgress")}
                        </h2>
                        <p class="mt-2 max-w-3xl text-sm text-muted-foreground">
                          {tr("ui.stacksIdServersServerId.theOldProviderGenerationCannot")}
                        </p>
                      {:else if hasLegacyOrUnboundCustody()}
                        <h2 class="text-lg font-semibold text-foreground">
                          {tr("ui.stacksIdServersServerId.resolveStaleCustodyRecord")}
                        </h2>
                        <p class="mt-2 max-w-3xl text-sm text-muted-foreground">
                          {tr("ui.stacksIdServersServerId.thisServerIsALegacy")}
                        </p>

                        {#if showCustodyResolutionConfirmation}
                          <div
                            class="mt-4 rounded-lg border border-warning/40 bg-warning/10 p-4"
                            data-testid="server-custody-resolution-confirmation"
                          >
                            <p class="text-sm font-medium text-foreground">
                              {tr("ui.serverDetail.confirmProviderRemoval", { name: details.server.hostname })}
                            </p>
                            <p class="mt-1 text-sm text-muted-foreground">
                              {tr("ui.stacksIdServersServerId.thisOnlyArchivesTheStale")}
                            </p>
                            <div class="mt-4 flex flex-wrap gap-2">
                              <Button
                                variant="secondary"
                                testId="server-custody-resolution-confirm-button"
                                onclick={resolveCustody}
                                disabled={actionLoading !== null}
                              >
                                <Trash2 class="h-4 w-4" />
                                {actionLoading === "resolve-custody"
                                  ? tr("ui.custodyLeasesPanel.resolving")
                                  : tr("ui.homelabDashboardPage.resolveRecord")}
                              </Button>
                              <Button
                                variant="secondary"
                                onclick={() =>
                                  (showCustodyResolutionConfirmation = false)}
                                disabled={actionLoading !== null}
                              >
                                {tr("ui.importExportModal.cancel")}
                              </Button>
                            </div>
                          </div>
                        {:else}
                          <Button
                            variant="secondary"
                            class="mt-4"
                            testId="server-custody-resolution-button"
                            onclick={() => (showCustodyResolutionConfirmation = true)}
                            disabled={actionLoading !== null}
                          >
                            <Trash2 class="h-4 w-4" />
                            {tr("ui.stacksIdServersServerId.resolveStaleRecord")}
                          </Button>
                        {/if}
                      {:else}
                        <h2 class="text-lg font-semibold text-foreground">
                          {tr("ui.stacksIdServersServerId.decommissionServer")}
                        </h2>
                        <p class="mt-2 max-w-3xl text-sm text-muted-foreground">
                          {trParts("ui.serverDetail.decommissionIntro")[0]}<strong class="font-medium text-foreground">
                            {details.server.hostname}
                          </strong>{trParts("ui.serverDetail.decommissionIntro")[1]}
                        </p>

                        {#if showDecommissionConfirmation}
                          <div
                            class="mt-4 rounded-lg border border-destructive/40 bg-destructive/10 p-4"
                            data-testid="server-decommission-confirmation"
                          >
                            <p class="text-sm font-medium text-foreground">
                              {tr("ui.serverDetail.confirmDecommissionFor", { name: details.server.hostname })}
                            </p>
                            <p class="mt-1 text-sm text-muted-foreground">
                              {tr("ui.stacksIdServersServerId.servicesOnThisServerMay")}
                            </p>
                            <div class="mt-4 flex flex-wrap gap-2">
                              <Button
                                variant="destructive"
                                testId="server-decommission-confirm-button"
                                onclick={decommissionServer}
                                disabled={actionLoading !== null}
                              >
                                <Trash2 class="h-4 w-4" />
                                {actionLoading === "decommission"
                                  ? tr("ui.custodyLeasesPanel.decommissioning")
                                  : tr("ui.stacksIdServersServerId.confirmDecommission")}
                              </Button>
                              <Button
                                variant="secondary"
                                onclick={() => (showDecommissionConfirmation = false)}
                                disabled={actionLoading !== null}
                              >
                                {tr("ui.importExportModal.cancel")}
                              </Button>
                            </div>
                          </div>
                        {:else}
                          <Button
                            variant="destructive"
                            class="mt-4"
                            testId="server-decommission-button"
                            onclick={() => (showDecommissionConfirmation = true)}
                            disabled={actionLoading !== null}
                          >
                            <Trash2 class="h-4 w-4" />
                            {tr("ui.stacksIdServersServerId.decommissionServer")}
                          </Button>
                        {/if}
                      {/if}
                    {:else if canDetachSelfOwnedServer}
                      <h2 class="text-lg font-semibold text-foreground">
                        {tr("ui.stacksIdServersServerId.detachSelfOwnedServer")}
                      </h2>
                      <p class="mt-2 max-w-3xl text-sm text-muted-foreground">
                        {trParts("ui.serverDetail.detachIntro")[0]}<strong class="font-medium text-foreground">
                          {details.server.hostname}
                        </strong>{trParts("ui.serverDetail.detachIntro")[1]}
                      </p>

                      {#if showDetachConfirmation}
                        <div
                          class="mt-4 rounded-lg border border-destructive/40 bg-destructive/10 p-4"
                          data-testid="server-detach-confirmation"
                        >
                          <p class="text-sm font-medium text-foreground">
                            {tr("ui.serverDetail.confirmDetachFor", { name: details.server.hostname })}
                          </p>
                          <p class="mt-1 text-sm text-muted-foreground">
                            {tr("ui.stacksIdServersServerId.theAgentIdentityWillBe")}
                          </p>
                          <p class="mt-1 text-sm text-muted-foreground">
                            {tr("guard.detach.ownAddress")}
                          </p>
                          <div class="mt-4 flex flex-wrap gap-2">
                            <Button
                              variant="destructive"
                              testId="server-detach-confirm-button"
                              onclick={detachServer}
                              disabled={actionLoading !== null}
                            >
                              <Trash2 class="h-4 w-4" />
                              {actionLoading === "detach"
                                ? tr("ui.stacksIdServersServerId.detaching")
                                : tr("ui.stacksIdServersServerId.confirmDetach")}
                            </Button>
                            <Button
                              variant="secondary"
                              onclick={() => (showDetachConfirmation = false)}
                              disabled={actionLoading !== null}
                            >
                              {tr("ui.importExportModal.cancel")}
                            </Button>
                          </div>
                        </div>
                      {:else}
                        <Button
                          variant="destructive"
                          class="mt-4"
                          testId="server-detach-button"
                          onclick={() => (showDetachConfirmation = true)}
                          disabled={actionLoading !== null}
                        >
                          <Trash2 class="h-4 w-4" />
                          {tr("ui.stacksIdServersServerId.detachServer")}
                        </Button>
                      {/if}
                    {:else}
                      <p class="mt-2 text-sm text-muted-foreground">
                        {tr("ui.stacksIdServersServerId.thisServerHasNoManaged")}
                      </p>
                    {/if}
                  </div>
                </div>
              </div>
            </section>
          {/if}
        {/if}
      {/snippet}
    </Tabs>
  {/if}
</div>
