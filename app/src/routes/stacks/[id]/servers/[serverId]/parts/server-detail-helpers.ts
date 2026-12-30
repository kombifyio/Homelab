import { parseApiError } from "#lib/api/errors.js";
import { heldByOwnHome, type CanonicalServer } from "#lib/api/registry.js";
import {
  getRuntimeLogs,
  streamRuntimeLogs,
  type RuntimeLogEntry,
} from "#lib/api/runtime-logs.js";
import type {
  MonthlyRuntimeStatus,
  StackServerAddress,
  StackServerDetailsPayload,
  StackServerEndpoint,
} from "#lib/api/stacks.js";
import { isLegacyOrUnboundCustody } from "#lib/custody/server-custody.js";
import { applicationEntryUrl } from "#lib/dashboard/homelab-model.js";
import { serviceOpenUrl } from "#lib/service-card-adapter.js";
import { stateLabel, tr } from "#lib/i18n.svelte.js";
import { placeUseCasesHref, serverHistoryHref } from "#lib/server-links.js";
import type { EntityAction } from "@kombiverselabs/ui/entity";
import {
  Activity,
  Play,
  Plus,
  RefreshCw,
  ShieldCheck,
  Square,
} from "@lucide/svelte";

export const SERVER_TABS = [
  "overview",
  "services",
  "ports",
  "checks",
  "logs",
  "settings",
] as const;

export type ServerTab = (typeof SERVER_TABS)[number];

export type ServerActionLoading =
  | "ssh"
  | "reconnect"
  | "start"
  | "stop"
  | "decommission"
  | "detach"
  | "resolve-custody"
  | null;

export type PowerState = "running" | "stopped" | "busy" | "unknown";

export interface PersistedAccessContext {
  host: string;
  user: string;
  port: number;
}

export function managedLeaseId(
  details: StackServerDetailsPayload | null,
): string {
  return details?.server.lease_id?.trim() || "";
}

export function hasLegacyOrUnboundCustody(
  details: StackServerDetailsPayload | null,
): boolean {
  return details ? isLegacyOrUnboundCustody(details.server) : false;
}

export function persistedAccessContext(
  details: StackServerDetailsPayload | null,
  runtimeStatus: MonthlyRuntimeStatus | null,
): PersistedAccessContext {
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

export function statusKind(status: string): "ok" | "warn" | "error" | "off" {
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

export function formatStatus(status: string): string {
  return stateLabel(status);
}

export function runtimeLogKey(entry: RuntimeLogEntry): string {
  return `${entry.timestamp}:${entry.source || ""}:${entry.job_id || ""}:${entry.message}`;
}

export function runtimeLogLevelClass(level: string): string {
  if (level === "error") return "text-destructive";
  if (level === "warn") return "text-warning";
  return "text-muted-foreground";
}

export function mergeRuntimeLogs(
  existing: RuntimeLogEntry[],
  incoming: RuntimeLogEntry[],
): RuntimeLogEntry[] {
  const byKey = new Map(existing.map((entry) => [runtimeLogKey(entry), entry]));
  for (const entry of incoming) byKey.set(runtimeLogKey(entry), entry);
  return [...byKey.values()]
    .sort((a, b) => Date.parse(b.timestamp) - Date.parse(a.timestamp))
    .slice(0, 500);
}

export function subscribeRuntimeLogs(params: {
  agentId?: string;
  serverId?: string;
  onEntries: (entries: RuntimeLogEntry[]) => void;
  onError: (message: string) => void;
}): () => void {
  const logScope = { agentId: params.agentId, serverId: params.serverId };
  let active = true;
  const merge = (entries: RuntimeLogEntry[]) => {
    if (!active) return;
    params.onEntries(entries);
  };
  const refresh = async () => {
    try {
      merge(await getRuntimeLogs(logScope));
    } catch (err) {
      if (active) params.onError(parseApiError(err).message);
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
      if (active) {
        params.onError(tr("ui.stacksIdServersServerId.liveStreamReconnecting"));
      }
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
}

export function serverOSLabel(
  details: StackServerDetailsPayload | null,
): string {
  const server = details?.server;
  if (!server) {
    return `${tr("ui.serverCard.osUnknown")}/${tr("ui.serverCard.archUnknown")}`;
  }
  const os = server.os?.trim() || tr("ui.serverCard.osUnknown");
  const version = server.os_version?.trim();
  const osWithVersion =
    version && !os.toLowerCase().includes(version.toLowerCase())
      ? `${os} ${version}`
      : os;
  return `${osWithVersion}/${server.arch?.trim() || tr("ui.serverCard.archUnknown")}`;
}

export function serverAddresses(
  details: StackServerDetailsPayload | null,
): StackServerAddress[] {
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

export function stackKitName(
  details: StackServerDetailsPayload | null,
): string {
  return (
    details?.server.stackkit?.name?.trim() ||
    details?.server.stackkit?.catalog_ref?.trim() ||
    "StackKit"
  );
}

export function stackKitVariant(
  details: StackServerDetailsPayload | null,
): string {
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

export function safeEndpointHref(
  endpoint: StackServerEndpoint,
  services: StackServerDetailsPayload["services"],
): string | null {
  const health = endpoint.health?.trim().toLowerCase();
  if (health !== "healthy" && health !== "ok" && health !== "reachable") {
    return null;
  }
  const url = serviceOpenUrl({ open_url: endpoint.url });
  if (!url) return null;
  const service = endpoint.service_id
    ? services?.find((candidate) => candidate.id === endpoint.service_id)
    : undefined;
  return applicationEntryUrl(service ? [service] : [], url) ?? null;
}

export function backHref(): string {
  return "/dashboard";
}

export function isHostUnitFailing(status: string): boolean {
  return ["error", "failed", "unhealthy", "degraded"].includes(
    status.toLowerCase(),
  );
}

export function isServerDisconnected(
  details: StackServerDetailsPayload | null,
  canonicalServer: CanonicalServer | null,
): boolean {
  return canonicalServer
    ? canonicalServer.connection.state === "offline" ||
        canonicalServer.connection.state === "revoked"
    : details?.server.status === "offline";
}

export function isModernCloudServer(
  details: StackServerDetailsPayload | null,
  canonicalServer: CanonicalServer | null,
): boolean {
  return (
    (details?.stack.stackkit_id === "modern-homelab" ||
      details?.server.stackkit?.catalog_ref === "modern-homelab") &&
    (details?.server.hostname === "cloud-edge" ||
      canonicalServer?.environment_class === "cloud")
  );
}

export function resolvePowerState(
  details: StackServerDetailsPayload | null,
  runtimeStatus: MonthlyRuntimeStatus | null,
): PowerState {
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
  if (["running", "active", "started", "on", "ready"].includes(raw)) {
    return "running";
  }
  if (["stopped", "off", "shutoff", "shutdown", "halted"].includes(raw)) {
    return "stopped";
  }
  return "unknown";
}

export interface ServerMenuActionsInput {
  details: StackServerDetailsPayload | null;
  canonicalServer: CanonicalServer | null;
  actionLoading: ServerActionLoading;
  powerState: PowerState;
  serverDisconnected: boolean;
  onRequestSSHInfo: () => void;
  onReconnectServer: () => void;
  onChangePower: (action: "start" | "stop") => void;
}

export function buildServerMenuActions(
  input: ServerMenuActionsInput,
): EntityAction[] {
  const { details, canonicalServer, actionLoading, powerState } = input;
  if (!details) return [];
  const busy = actionLoading !== null;
  const items: EntityAction[] = [];
  if (managedLeaseId(details)) {
    items.push({
      id: "access",
      label:
        actionLoading === "ssh"
          ? tr("ui.stacksIdServersServerId.checking")
          : tr("ui.stacksCreatingCreationLease.access"),
      icon: ShieldCheck,
      state: busy ? "disabled" : "ready",
      onSelect: input.onRequestSSHInfo,
    });
    if (input.serverDisconnected) {
      items.push({
        id: "reconnect",
        label:
          actionLoading === "reconnect"
            ? tr("ui.homelabDashboardPage.reconnecting")
            : tr("ui.homelabDashboardPage.reconnect"),
        icon: RefreshCw,
        state: busy ? "disabled" : "ready",
        onSelect: input.onReconnectServer,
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
        onSelect: () => input.onChangePower("start"),
      },
      {
        id: "stop",
        label: tr("ui.stacksId.stop"),
        icon: Square,
        state:
          busy || powerState === "busy" || powerState === "stopped"
            ? "disabled"
            : "ready",
        onSelect: () => input.onChangePower("stop"),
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
}
