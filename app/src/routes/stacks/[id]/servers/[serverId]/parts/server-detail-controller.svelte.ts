import { goto } from "$app/navigation";
import { page } from "$app/state";
import { parseApiError } from "#lib/api/errors.js";
import { serverRefusesSettings } from "#lib/api/guard.js";
import {
  getServerPortInventory,
  type ServerPortInventory,
} from "#lib/api/port-inventory.js";
import {
  detachSelfOwnedServer,
  getCanonicalServer,
  type CanonicalServer,
} from "#lib/api/registry.js";
import type { RuntimeLogEntry } from "#lib/api/runtime-logs.js";
import {
  decommissionMonthlyRuntime,
  getMonthlyRuntimeSSHInfo,
  getStackServerDetails,
  reconnectMonthlyRuntime,
  resolveMonthlyRuntimeCustody,
  startMonthlyRuntime,
  stopMonthlyRuntime,
  type MonthlyRuntimeStatus,
  type StackServerDetailsPayload,
} from "#lib/api/stacks.js";
import { isGatewayLoginRedirecting } from "#lib/auth/session-recovery.js";
import { confirmInApp } from "#lib/dialogs/in-app-dialog.js";
import { tr } from "#lib/i18n.svelte.js";
import {
  mergeServerDetailsPayload,
  retainServerDetailsSnapshot,
  serverDetailsIdentity,
} from "#lib/server-details-snapshot.js";
import { authHandler } from "#lib/stores/authHandler.svelte.js";
import { toast } from "#lib/stores/toast.js";
import type { EntityAction } from "@kombiverselabs/ui/entity";
import type { TabItem } from "@kombiverselabs/ui/primitives";
import {
  buildServerMenuActions,
  hasLegacyOrUnboundCustody,
  isHostUnitFailing,
  isModernCloudServer,
  isServerDisconnected,
  managedLeaseId,
  mergeRuntimeLogs,
  persistedAccessContext,
  resolvePowerState,
  SERVER_TABS,
  subscribeRuntimeLogs,
  type PersistedAccessContext,
  type PowerState,
  type ServerActionLoading,
  type ServerTab,
} from "./server-detail-helpers.js";

export class ServerDetailController {
  readonly stackId = $derived(page.params.id);
  readonly serverId = $derived(page.params.serverId);

  details = $state<StackServerDetailsPayload | null>(null);
  canonicalServer = $state<CanonicalServer | null>(null);
  portInventory = $state<ServerPortInventory | null>(null);
  portInventoryError = $state<string | null>(null);
  loading = $state(true);
  refreshing = $state(false);
  driveRefreshKey = $state(0);
  error = $state<string | null>(null);
  sessionRenewalRequired = $state(false);
  actionError = $state<string | null>(null);
  showDecommissionConfirmation = $state(false);
  showDetachConfirmation = $state(false);
  showCustodyResolutionConfirmation = $state(false);
  actionLoading = $state<ServerActionLoading>(null);
  lifecycleBusy = $state(false);
  runtimeStatus = $state<MonthlyRuntimeStatus | null>(null);
  runtimeLogs = $state<RuntimeLogEntry[]>([]);
  runtimeLogsError = $state<string | null>(null);
  activeTab = $state<ServerTab>("overview");

  private loadGeneration = 0;
  private loadedIdentity = "";

  readonly bindingRepair = $derived(
    this.canonicalServer?.capabilities?.binding_repair?.required === true,
  );

  // The stored StackSpec holds settings this server's release refuses: either
  // Homelab prepared their correction or the server itself reported it.
  readonly settingsRefused = $derived(
    Boolean(this.details?.privileged_route_decision) ||
      serverRefusesSettings(this.canonicalServer),
  );

  // The server's own Linux units are no app of the home: the Services tab lists
  // the apps and keeps the units in a collapsed technical block.
  readonly appServices = $derived(
    (this.details?.services ?? []).filter((service) => !service.host_unit),
  );

  readonly hostUnits = $derived(
    (this.details?.services ?? []).filter((service) => service.host_unit),
  );

  readonly hostUnitsFailing = $derived(
    this.hostUnits.filter((service) => isHostUnitFailing(service.status))
      .length,
  );

  readonly serverTabs = $derived<TabItem[]>(
    SERVER_TABS.map((id) => ({ id, label: tr(`serverPage.tab.${id}`) })),
  );

  readonly managedLeaseId = $derived(managedLeaseId(this.details));

  readonly hasLegacyOrUnboundCustody = $derived(
    hasLegacyOrUnboundCustody(this.details),
  );

  readonly persistedAccess = $derived<PersistedAccessContext>(
    persistedAccessContext(this.details, this.runtimeStatus),
  );

  // The server API decides which servers its owner may detach.
  readonly canDetachSelfOwnedServer = $derived(
    this.canonicalServer?.allowed_actions?.includes("detach") === true,
  );

  readonly isDecommissionedManagedRuntime = $derived(
    Boolean(
      this.managedLeaseId &&
      this.details?.server.capabilities?.lifecycle_state === "decommissioned",
    ),
  );

  readonly isManagedRuntimeCleanupStarted = $derived(
    Boolean(
      this.managedLeaseId &&
      ["decommissioning", "decommissioned"].includes(
        this.details?.server.capabilities?.lifecycle_state || "",
      ),
    ),
  );

  readonly copyKeyServerId = $derived(
    this.details?.server.server_id ||
      this.canonicalServer?.id ||
      this.serverId ||
      "",
  );

  readonly modernCloudServer = $derived(
    isModernCloudServer(this.details, this.canonicalServer),
  );

  // Disconnected as this page already reads it for access and drive health.
  readonly serverDisconnected = $derived(
    isServerDisconnected(this.details, this.canonicalServer),
  );

  // The managed server's power state. Unknown stays actionable both ways: a
  // state the API did not report must never lock the person out.
  readonly powerState = $derived<PowerState>(
    resolvePowerState(this.details, this.runtimeStatus),
  );

  // This server's own actions: the one menu at the end of the title line, at
  // every width.
  readonly serverMenuActions = $derived<EntityAction[]>(
    buildServerMenuActions({
      details: this.details,
      canonicalServer: this.canonicalServer,
      actionLoading: this.actionLoading,
      powerState: this.powerState,
      serverDisconnected: this.serverDisconnected,
      onRequestSSHInfo: () => void this.requestSSHInfo(),
      onReconnectServer: () => void this.reconnectServer(),
      onChangePower: (action) => void this.changePower(action),
    }),
  );

  setTab = (tab: string) => {
    const next = SERVER_TABS.find((id) => id === tab);
    if (next) this.activeTab = next;
  };

  setLifecycleBusy = (busy: boolean) => {
    this.lifecycleBusy = busy;
  };

  setShowDecommissionConfirmation = (show: boolean) => {
    this.showDecommissionConfirmation = show;
  };

  setShowDetachConfirmation = (show: boolean) => {
    this.showDetachConfirmation = show;
  };

  setShowCustodyResolutionConfirmation = (show: boolean) => {
    this.showCustodyResolutionConfirmation = show;
  };

  connectRuntimeLogs(): (() => void) | undefined {
    const agentId = this.details?.server.agent_id?.trim();
    const observedServerId = this.details?.server.id?.trim();
    if (this.activeTab !== "logs" || (!agentId && !observedServerId)) return;
    return subscribeRuntimeLogs({
      agentId,
      serverId: observedServerId,
      onEntries: (entries) => {
        this.runtimeLogs = mergeRuntimeLogs(this.runtimeLogs, entries);
        this.runtimeLogsError = null;
      },
      onError: (message) => {
        this.runtimeLogsError = message;
      },
    });
  }

  load = async () => {
    const stackId = this.stackId;
    const serverId = this.serverId;
    if (!stackId || !serverId) return;
    this.driveRefreshKey++;
    const identity = serverDetailsIdentity(stackId, serverId);
    const mine = ++this.loadGeneration;
    const retain = retainServerDetailsSnapshot(
      this.details,
      this.loadedIdentity,
      stackId,
      serverId,
    );
    const current = () =>
      mine === this.loadGeneration &&
      serverDetailsIdentity(this.stackId || "", this.serverId || "") ===
        identity;

    if (retain) {
      this.refreshing = true;
      this.loading = false;
    } else {
      this.details = null;
      this.canonicalServer = null;
      this.portInventory = null;
      this.portInventoryError = null;
      this.loading = true;
      this.refreshing = false;
    }
    this.error = null;
    this.sessionRenewalRequired = false;

    const detailsReq = getStackServerDetails(stackId, serverId).then((next) => {
      if (!current()) return;
      this.details = mergeServerDetailsPayload(this.details, next);
      this.loadedIdentity = identity;
    });
    const canonicalReq = getCanonicalServer(serverId)
      .then((next) => {
        if (!current()) return;
        this.canonicalServer = next;
      })
      .catch(() => {
        if (!current()) return;
        if (!retain) this.canonicalServer = null;
      });
    const portsReq = getServerPortInventory(serverId)
      .then((next) => {
        if (!current()) return;
        this.portInventory = next;
        this.portInventoryError = null;
      })
      .catch((err) => {
        if (!current()) return;
        if (!retain) this.portInventory = null;
        this.portInventoryError = parseApiError(err).message;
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
        this.loading = false;
        this.refreshing = false;
        return;
      }
      if (parsed.isAuthError) {
        const outcome = await authHandler.handleUnauthorized(
          () => this.load(),
          undefined,
          detailsSettled.reason,
        );
        if (outcome === "redirecting") {
          return;
        }
        if (outcome === "reauth_required") this.sessionRenewalRequired = true;
        this.loading = false;
        this.refreshing = false;
        return;
      }
      this.error = parsed.message;
    }
    this.loading = false;
    this.refreshing = false;
  };

  requestSSHInfo = async () => {
    const leaseId = this.managedLeaseId;
    if (!leaseId) return;
    this.actionLoading = "ssh";
    this.actionError = null;
    try {
      this.runtimeStatus = await getMonthlyRuntimeSSHInfo(leaseId);
      await this.load();
    } catch (err) {
      const parsed = parseApiError(err);
      this.actionError =
        parsed.message ||
        tr("ui.stacksIdServersServerId.couldNotLoadServerAccess");
    } finally {
      this.actionLoading = null;
    }
  };

  reconnectServer = async () => {
    const leaseId = this.managedLeaseId;
    if (!leaseId) return;
    this.actionLoading = "reconnect";
    this.actionError = null;
    try {
      this.runtimeStatus = await reconnectMonthlyRuntime(leaseId);
      await this.load();
    } catch (err) {
      const parsed = parseApiError(err);
      this.actionError =
        parsed.message || tr("ui.stacksIdServersServerId.reconnectFailed");
    } finally {
      this.actionLoading = null;
    }
  };

  changePower = async (action: "start" | "stop") => {
    const leaseId = this.managedLeaseId;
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
    this.actionLoading = action;
    this.actionError = null;
    try {
      this.runtimeStatus =
        action === "start"
          ? await startMonthlyRuntime(leaseId)
          : await stopMonthlyRuntime(leaseId);
      toast.success(
        tr(
          action === "start"
            ? "stackDetail.toast.starting"
            : "stackDetail.toast.stopping",
        ),
      );
      await this.load();
    } catch (err) {
      const parsed = parseApiError(err);
      this.actionError =
        parsed.message || tr("ui.stacksId.monthlyRuntimeActionFailed");
    } finally {
      this.actionLoading = null;
    }
  };

  decommissionServer = async () => {
    const leaseId = this.managedLeaseId;
    if (!leaseId) return;
    this.actionLoading = "decommission";
    this.actionError = null;
    try {
      this.runtimeStatus = await decommissionMonthlyRuntime(leaseId);
      this.showDecommissionConfirmation = false;
      await this.load();
    } catch (err) {
      const parsed = parseApiError(err);
      this.actionError =
        parsed.message || tr("ui.stacksIdServersServerId.decommissionFailed");
    } finally {
      this.actionLoading = null;
    }
  };

  detachServer = async () => {
    if (!this.serverId || !this.stackId || !this.canDetachSelfOwnedServer) {
      return;
    }
    this.actionLoading = "detach";
    this.actionError = null;
    try {
      await detachSelfOwnedServer(this.serverId);
      this.showDetachConfirmation = false;
      await goto("/dashboard");
    } catch (err) {
      const parsed = parseApiError(err);
      this.actionError =
        parsed.message || tr("ui.stacksIdServersServerId.serverDetachFailed");
    } finally {
      this.actionLoading = null;
    }
  };

  resolveCustody = async () => {
    const leaseId = this.managedLeaseId;
    if (!leaseId || !this.hasLegacyOrUnboundCustody) return;
    this.actionLoading = "resolve-custody";
    this.actionError = null;
    try {
      this.runtimeStatus = await resolveMonthlyRuntimeCustody(leaseId);
      this.showCustodyResolutionConfirmation = false;
      await this.load();
    } catch (err) {
      const parsed = parseApiError(err);
      this.actionError =
        parsed.message ||
        tr("ui.stacksIdServersServerId.custodyResolutionFailed");
    } finally {
      this.actionLoading = null;
    }
  };
}

export function createServerDetailController(): ServerDetailController {
  return new ServerDetailController();
}
